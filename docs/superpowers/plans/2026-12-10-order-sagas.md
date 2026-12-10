# Order Sagas Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every order and every refund of commerce is supervised by one `commerce.saga` row advanced in the same transaction as its domain row, so that a paid order without tickets, a refund waiting for a human and a stuck remote step are visible in one place, retryable by staff, and proven once-only across crashes.

**Architecture:** Orchestrated saga inside the commerce core (spec §10.2): `backend/internal/saga` is a business-free engine (definition, pure `advance`, store, deadline job, reply consumer, metrics); `orders/saga_purchase.go` and `payments/saga_refund.go` hold the two definitions. `payments.Apply`, `inventory.*` and `refund.execute` stay the step bodies; the engine only records and supervises, and never fails a domain transaction. Ticketing and notification answer on `dticket.commerce.fulfilment.v1` / `dticket.notification.email.v1`; commerce consumes them in group `commerce.saga-replies`. Everything is dark until `SAGA_CUTOFF` is set; which orders it then supervises is decided by the database's own timestamps (the Cutoff matrix).

**Tech Stack:** Go (pgx v5, goose v3, franz-go through `platform/kafkax`, testcontainers-go), Postgres 16, Kafka (`apache/kafka:4.4.0`), protobuf + buf, chi, k6 (`grafana/k6:0.54.0`, existing), Playwright, vitest (`apps/admin`), nginx route tables.

**Spec:** docs/superpowers/specs/2026-12-09-architecture-v2-design.md (§10; §6.3; §14; §16 P3)

**Base:** HEAD `4d9d0a7` (phase P0 finished); execution branch `feat/order-sagas`.

**Out of scope (separate later plans, same phase P3 unless noted):** topic ownership table + `TestTierRules` (§5.5, §6.2); `commerce.scope-state` emit → backfill → verify → switch (§6.2); `<db>.inbound_parked` for inbound topics (§6.2, §11.4 — see C19); `notification.request` + templates (§5.6) — until then `email.*` is produced from today's `tickets.issued` path; `waitingroom.locked_customer` (§6.1); `vertical` columns on `orders` / `refund` / scope tables and `dt-vertical` on every event (§5.5) — this plan writes `saga.vertical` and puts `dt-vertical` only on the saga's own records; `TestModuleTableOwnership` (§5.3, P7); staff roles, `aal2`, fresh `auth_time` (Ory Kratos, P1/P2, §7.6); BlockCustomer durable driver (§7.5); go-kratos tree (P4+); the VNPay-sandbox run of the refund crash test (§14 — needs the merchant refund API enabled and the secret in `.env`: an owner-run step, Task 20 writes the procedure). Minimal slices pulled in, with reason: `outbox.headers` in **all six** chains, not only commerce's (one relay binary reads the column in every service; §6.3 asks for one migration per chain anyway); a relay + producer in notification (its outbox exists, nothing publishes it; `email.*` cannot reach commerce otherwise); one column `commerce.refund.call_budget` (a staff retry needs a call budget that survives the job, R3 / I-3).

## Spec ↔ code conflicts and my rulings

The spec is binding; each ruling is the smallest reading of it that today's code can carry. "Cost if wrong" is what must be redone. R1–R9 are the controller's rulings on review 1 and override C-rows where they differ.

| # | Spec says | Code says (reference) | Ruling | Cost if wrong |
|---|---|---|---|---|
| C1 | `ordering.Create`, `payment.Apply` | `orders.(*Service).Create` (`orders/create.go:177`), `payments.(*Service).Apply` (`payments/apply.go:156`) | Same functions; the plan uses the real names | none |
| C2 | Routes need role `finance`; `resolve` needs a fresh `auth_time` (§10.5) | `adapters.StaffAuth.Verify` returns a staff id only; `RealStaffAuth` answers 401 to everything (`wr/adapters/staff_auth.go:25`) | Routes go through `commercehttp.staffRoute` like `/v1/admin/risk-flags`; see R2 | P1 adds one check per route |
| C3 | Steps P3 `CAPTURE` and P5 `NOTIFY`; `fulfilment.completed` → `COMPLETED` | — | `CAPTURE` is never a resting step. `NOTIFY` is a `saga_step` row + the `degraded` flag on an already `COMPLETED` saga; its 30 min timer is armed only when the order's buyer e-mail passes `platform.NormalizeEmail` (notification sends nothing otherwise, `mail/consumer.go:83–90`) | a step constant and one transition |
| C4 | Table: `RUNNING,HOLD` + attempt inserted → `PAYMENT_ATTEMPT`; nothing for a second attempt | a retry inserts another attempt (`payments/attempt.go:259`) | `RUNNING,PAYMENT_ATTEMPT` + attempt inserted is a listed no-op | one table row |
| C5 | Table has no row for a `PENDING_PAYMENT` order whose hold is gone | `apply.go:231` takes `late()` from `PENDING_PAYMENT` | `markPaid` always sends the one trigger `captured`; `RUNNING` pre-pivot and `COMPENSATED` are both listed sources. The refund branch leaves the PurchaseSaga unchanged + child RefundSaga | one table row |
| C6 | R1 `APPROVE`: "4 h waiting → alert" | `AMOUNT_MISMATCH` refund is `REQUESTED`, no job (`apply.go:351`) | The child starts `WAITING_HUMAN, APPROVE` with no timer; the 4 h alert is the gauge `dticket_saga_waiting_human_oldest_seconds` | one state constant + a timer |
| C7 | R2: "63 min of gateway errors → `STUCK` (= `REFUND_STALLED`)" | `refundStalled` opens the incident after 7 failures in a row, **once per refund ever** (`payments/refund.go:84–92`) | `STUCK` is written where the incident row is inserted; R2 has no `saga.deadline` job. The once-ever check becomes "no `OPEN` incident of this refund", and a staff retry resolves the open one, so a retried refund can become `STUCK` again | a timer |
| C8 | `POST /v1/admin/refunds/{id}/approve|reject` is "the missing staff flow for `MANUAL_REQUIRED`" | approve / reject only make sense on `REQUESTED` | See R3 | route semantics |
| C9 | Replies carry `dt-idempotency-key` = step key; "a reply for an unknown saga goes to the DLQ" | ticketing / notification do not know saga ids | Saga ids are deterministic (`saga.ID(kind,key)`, UUIDv5). Participants echo the key they received (empty when none). The consumer locates the saga by order id; DLQ only for: no such order, or a key naming another saga id. Missing row: see R8 | consumer lookup |
| C10 | `fulfilment.failed` = "permanent, a human is needed" | `tickets.issue` retries (`issue.go:98–125`) | Emitted when the `tickets.issue` job uses its last attempt, at once for an undecodable snapshot, and on a requested retry of a non-issuable order | emit points |
| C11 | `fulfilment.revert_requested {orderId, lineIds, attempt}` | ticketing derives the void reason from the refund kind (`void.go:31`) | The command also carries `refundKind` | one proto field |
| C12 | `email.{sent,failed}` "finally written" | notification has an outbox table, no relay, no producer, no route | Add `NotificationRoutes`, a producer and the relay to notification | — |
| C13 | Backfill: `COMPLETED` "with note `pre-saga`" | the DDL has `note` on `saga_step` only | A `saga_step (FULFIL, execute, DONE, actor 'backfill', note 'pre-saga')` row | — |
| C14 | "invariant replacing I5" | `inventory/invariants.sql` is parameterless, shared with e2e / k6, pinned at 10 blocks | The saga invariants need the cutoff: Go (`payments/saga_invariants.go`, S1–S3), run in the hourly `inventory.invariants` task; their scope is the Cutoff matrix (R12) | file location |
| C15 | `Advance` runs "inside the refund job, in its transaction" | `handleRefund` writes its call claim, `FAILED` and error counters as single statements without the order lock (`refund.go:256–277`) | No `Advance` there. Only the transactions that take the order lock advance: `refundSucceeded`, `refundManual`, and a new small tx around the `REFUND_STALLED` insert | — |
| C16 | "Only an infrastructure error propagates"; on anything else "upsert … implied state, set `last_error`" | a failed statement aborts a Postgres transaction; `pgerr.TxRetry` retries `40P01` / `55P03` | `Advance` works inside a savepoint. **Propagated** (by SQLSTATE class): `08*`, `53*`, `57*`, `58*`, `XX*`, `40P01`, `40001`, `55P03`, context errors, and any non-Postgres error. **Swallowed**: `22*`, `23*`, `42*` only — `ROLLBACK TO SAVEPOINT`, then in a fresh savepoint one `UPDATE saga SET last_error`, P1 log, metric, `nil`. S1–S3 are the backstop for a row the swallow path could not repair | — |
| C17 | Gateway mock "a separate process with durable state" | `payments.Mock` keeps maps per process | `cmd/mockgateway` (our own image, file-backed); see R5 | — |
| C18 | Order status `FULFILLED` | `orders.StatusFulfilled` exists, never written | The saga never writes it | none |
| C19 | §6.2: inbound topics park invalid records in `<db>.inbound_parked` and never block; §10.3: replies go to a DLQ after 5 | `kafkax` has DLQ groups, no `inbound_parked` | §10.3 is the specific rule for this group: `commerce.saga-replies` is a DLQ group. `inbound_parked` arrives with the backbone plan | consumer config |
| R1 | — | bench stack = compose project `dticket` on the live stack's host ports | k6 baseline and gate run only inside windows the **controller** opens (`pnpm full:down`, a compose `stop`). Inside a window the implementer may create / seed / run project `dticket` and must end with `stop-stack.sh` (compose `stop`, never `down`); the controller restarts the live stack with `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full start`. Tasks 1 and 19 say "STOP and hand back" at the exact step | — |
| R2 | — | C2 | Admin saga / refund routes work only with `STAFF_AUTH_MODE=mock` until P1. Exit criterion "`MANUAL_REQUIRED` has a staff flow": **closed in dev, open in prod pending P1** | — |
| R3 | — | C8; `refund.go:208` ("no proof the earlier call did not happen") | approve / reject act on `REQUESTED` only. At `GATEWAY_REFUND`: **resolve only from `WAITING_HUMAN`** (`MANUAL_REQUIRED`); from `STUCK` it is 409 with the message "wait for the refund to leave the stalled state". Retry from `WAITING_HUMAN`, or from `STUCK` only when no live `refund.execute` job of the refund exists | double payout |
| R4 | §10.4 introduction | — | A future-dated `SAGA_CUTOFF` is accepted. An order created before the cutoff is **always** handled silently (no P1, no `unexpected` metric, no `last_error`), row missing or present. Refined by R10–R12 and the Cutoff matrix | — |
| R5 | — | C17 | The durable mock is ON by default in the compose `full` profile; `.env.example` leaves `MOCK_GATEWAY_URL` empty; a failed remote `SetResult` is logged and the IPN goes on; compose `commerce` `depends_on: mock-gateway` | — |
| R6 | §14 chaos "ticketing down 10 min" | — | CH-21 keeps ticketing down 6 min by default; the P3 exit run uses `CH21_FULL=1` (10 min) | — |
| R7 | no row for "refunded before fulfilled" | `issue()` returns nil without a reply for a non-issuable order (`issue.go:109`) | A paid order **fully** refunded while its PurchaseSaga is at `FULFIL` closes it `COMPENSATED` in the R3 `APPLY` transaction (deadline disarmed); a partial refund leaves it at `FULFIL`; ticketing answers `fulfilment.reverted` for an order it never issued; a late `fulfilment.completed` never reopens it | two table rows |
| R8 | C9, §10.4 introduction | a new group starts at the topic start (`kafkax/consumer.go:219`) | A reply for a pre-cutoff order that has no saga row is acknowledged and dropped (no write, no DLQ); only the backfill creates rows for such orders. `Implied` for a paid order with `paid_at < cutoff` is `COMPLETED`, `past_pivot`, never arming a timer. The reply's `saga_step` upsert happens inside `Advance`, after the saga row exists. "Pre-cutoff" is made exact by R12 and the Cutoff matrix | — |
| R10 | review 2, N1 | — | The backfill never touches an existing saga row: it only creates rows for domain rows that have none. No "reconcile pass" over open rows of pre-cutoff orders exists (it would reset live `WAITING_HUMAN` / `STUCK` rows and close `REVERT_FULFILMENT` before the void is confirmed). With R11 no saga row can be written for a domain row born before the cutoff except by the backfill itself, by a later refund's ensure-parent, or by a capture at/after the cutoff — all after the cutoff on the database clock, when no pre-saga pod is left | — |
| R11 | review 2, N2 | `orders.created_at` is `DEFAULT now()` on the database clock; `insertOrder` neither sets nor reads it (`orders/create.go:306`) | One clock decides "pre-cutoff": the `created_at` / `paid_at` values **stored by the database**. `insertOrder`'s INSERT gains `RETURNING created_at`; `insertRefund` and `refundPaid` return the refund's `created_at`; `markPaid` uses the `paid_at` it reads back in `readSnapshot`. `Advance` never consults the application clock for the cutoff. Every path that calls `Advance` has its domain row (it just inserted it or holds its lock), so a saga without a domain row to gate on cannot occur | — |
| R12 | review 2, N3; §10.4 "orders paid after the cutoff" | — | "In scope" = the saga's own domain row was created at/after the cutoff **or** its order was paid at/after the cutoff (`saga.InScope`). S1 filters on `paid_at >= cutoff`. A reply is dropped only when the order has no saga row, was created before the cutoff, and `paid_at IS NULL OR paid_at < cutoff` (R15). The Cutoff matrix below is the single statement of these rules; tasks cite it | — |
| R13 | — | — | Confirmed: refund scope uses the refund's own stored `created_at`. A refund created at/after the cutoff on a pre-cutoff order is always supervised; its parent purchase row is ensured silently | — |
| R14 | §10.4 step 3: a pre-cutoff pending order reaching cancel or expiry gets its row created silently | Cutoff matrix row 1 | **Recorded deviation from the spec:** a pre-cutoff order that is cancelled or expires without ever being paid gets no saga row (nothing reads such a row; a later refund on it ensures the parent, R13) | one gate condition |
| R15 | §10.3: "a reply for an unknown saga goes to the DLQ (P1)" | — | A reply for an order created at/after the cutoff that has no saga row and was never paid is an impossible reply for an in-scope order: the handler returns a retryable error naming the order, so the record reaches the DLQ after 5 tries. The silent drop remains only for: no saga row AND order created before `C` AND (`paid_at IS NULL OR paid_at < C`) | — |
| R9 | — | — | Commit trailer `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`; base `4d9d0a7`; branch `feat/order-sagas` | — |

## Cutoff matrix (R4, R8, R10–R12) — the only statement of the introduction rules

`C` = `SAGA_CUTOFF`. All comparisons use values stored by the database (`orders.created_at`, `orders.paid_at`, `refund.created_at`); equality counts as "at/after". `saga.InScope(d, C)` = `!d.CreatedAt.Before(C) || (d.PaidAt != nil && !d.PaidAt.Before(C))`, where `d.CreatedAt` is the `created_at` of the saga's **own** domain row (the order for a purchase, the refund for a refund) and `d.PaidAt` is the order's. **Silent** = no P1 log, no `dticket_saga_unexpected_total`, `last_error` untouched.

Premise (R10): a saga row for a domain row created before `C` is written by exactly three paths, all of which run at/after `C` on the database clock — (1) silent creation for a pre-cutoff order **paid at/after `C`**; (2) the **backfill**; (3) a refund's **ensure-parent**: a refund created at/after `C` creates the purchase row of its pre-cutoff, possibly never-paid order, silently at the implied position (R13). Every other path needs an existing row.

PurchaseSaga, by order:

| Order created | Order paid | Saga row | `Advance` (any trigger of this order) | Reply consumer | S1–S3 | `commerce -backfill-sagas` |
|---|---|---|---|---|---|---|
| before `C` | never | missing | writes nothing (R14: also on cancel / expiry — a recorded deviation from §10.4 step 3); **except** ensure-parent for a refund created at/after `C`: row created silently at the implied position | acked and dropped | not considered | `PENDING_PAYMENT` → row at `HOLD` / `PAYMENT_ATTEMPT`, silent; `EXPIRED` / `CANCELLED` → no row |
| before `C` | never | present | listed transition, or implied position — always silent | applied, silent | not considered | untouched |
| before `C` | before `C` | missing | writes nothing; **except** ensure-parent for a refund created at/after `C`: row created silently, `COMPLETED`, no timer | acked and dropped | not considered | row `COMPLETED`, `past_pivot`, no timer, step note `pre-saga` |
| before `C` | before `C` | present | always silent | applied, silent (a no-op on `COMPLETED`) | not considered | untouched |
| before `C` | at/after `C` | missing | row created silently at the implied position (`RUNNING, FULFIL` + deadline), then the trigger applies | row created silently, reply applied | S1, S3 | row `RUNNING, FULFIL` + deadline, silent |
| before `C` | at/after `C` | present | listed transition; unlisted → implied, silent | applied | S1, S3 | untouched |
| at/after `C` | never | missing | `order_created` inserts it; any other trigger: created at the implied position, **unexpected (P1)** | **error → DLQ after 5 tries (P1)** (R15: an impossible reply for an in-scope order) | S2 (`PENDING_PAYMENT`) | row at the implied position, silent |
| at/after `C` | never | present | listed transition; unlisted → implied, **unexpected (P1)** | applied | S2, S3 | untouched |
| at/after `C` | at/after `C` | missing | created at the implied position, **unexpected (P1)** | row created (P1), reply applied | S1 | row `RUNNING, FULFIL` + deadline, silent |
| at/after `C` | at/after `C` | present | listed transition; unlisted → **unexpected (P1)** | applied | S1, S3 | untouched |

("created at/after, paid before" cannot exist.)

RefundSaga, by refund (R13): a refund **created at/after `C`** always gets its row when it is inserted (its parent purchase row is ensured first — created silently at the implied position when the order is from before `C`); unexpected states are P1. A refund **created before `C`**: no row until the backfill, which creates one for every non-terminal refund (silent); `Advance` on it before that writes nothing unless its order was paid at/after `C`; once it has a row it is always silent. Replies for a refund without a row follow the order's row of the table above (column "Reply consumer"): dropped only for an order created before `C` and not paid at/after `C` — **whether or not the reply carries a `dt-idempotency-key`** (commerce writes the refund's step key on `order.refunded` whenever the engine is enabled, also for a refund that has no row yet; the consumer, not the writer, applies the matrix). S2 considers open refunds with `refund.created_at >= C`; S3 considers refund sagas whose refund or order is in scope.

`ticketing -backfill-fulfilment -since C` re-emits `fulfilment.completed` for every issued order with `min(ticket.issued_at) >= C`; commerce treats each by the "Reply consumer" column.

## Global Constraints

- Never commit `go.work.sum`, `.idea/`, `.claude/`, `.dev/`, `.env`, `docs/superpowers/production-100k.html`, anything in `docs/system/diagrams`. Stage by explicit path (`git add <paths>`), never `git add -A` / `.`.
- No new third-party docker images (only images already in `docker-compose.yml`, plus images built from this repo's `backend/Dockerfile`). No new stateful infrastructure: no Temporal, no DTM, no schema registry.
- No `docker compose down` on `dticket-full` / `dticket`, no `down -v`, no `docker volume rm`, no prune, no Redis `FLUSH*`, no Kafka topic / consumer-group / log deletion. The stopped legacy container `dticket-full-postgres-1` is never removed.
- The live dev stack (`-p dticket-full`) is never started, stopped, exec'ed into or restarted by an implementer. Compose project `dticket` (the bench stack) is touched only inside a controller window (R1). All other verification uses testcontainers, or the throwaway project `-p dticket-saga` on shifted host ports with its own image tags (Task 18). Do not run `pnpm full:*`, `pnpm dev`, `pnpm e2e*` against the live projects.
- VNPay secret only in `.env`. Never read or print `.env` values. `.env.example` leaves `MOCK_GATEWAY_URL` empty (host binaries load that file).
- Do **not** approve (or reject, retry, resolve) the `AMOUNT_MISMATCH` refund on order `2af194af…`: a real dev-data refund awaiting the owner. No test, script or manual check in this plan targets the live databases.
- Migrations are forward-only and additive: the previous image must run on the new schema. Down sections drop only what the same file created.
- Integration tests carry build tag `int`; `cd backend && go test ./...` stays green without Docker.
- Public HTTP contract unchanged. Order status is **not** changed to `FULFILLED`. `/v1/admin/*` additions only.
- Every stock effect (`CreateHold`, `ConvertHoldToSold`, `ReleaseHold`, `Reacquire`, `ReleaseSold`) stays one commerce transaction; no saga step spans an inventory invariant.
- Lock order: sale scope (`FOR SHARE`) → `orders` → `payment_attempt` → inventory → `refund` → **`saga`**. Saga rows are locked `FOR NO KEY UPDATE` (never `FOR UPDATE`: a child insert takes `KEY SHARE` on its parent), only under the order lock of their order, and within one `Advance` **parent row first, then child row**; paths without an order lock (reply consumer, deadline job, admin, backfill) take `orders.LockOrder` first.
- Saga bookkeeping never fails a domain transition (C16).
- Hot-path budget. Before the pivot a transaction writes **one row of its own saga** and no `saga_step` / `saga.deadline` row (the child-creating branches `saleCancelled`, duplicate, late-refund, mismatch additionally insert the child row). Round trips added by `Advance`: `order_created` ≤ 1 (one pgx batch `SAVEPOINT; INSERT … ON CONFLICT DO NOTHING; RELEASE`); any other trigger ≤ 2 (batch 1 `SAVEPOINT; SELECT … FOR NO KEY UPDATE [; SELECT saga_step]`, batch 2 the writes + `RELEASE`). The step rows are read (inside batch 1) only for triggers that can cross or follow the pivot.
- The saga is dark until `SAGA_CUTOFF` is set (`saga.New` returns `nil`, every `(*Engine)` method is nil-safe, consumer and jobs not started). With a cutoff set, what `Advance`, the reply consumer, the invariants and the backfills do for an order is the **Cutoff matrix**; the application clock is never compared with the cutoff (R11).
- Exact values (spec §10): FULFIL deadline 5 min (`ticketing`); NOTIFY 30 min → flag only; REVERT_FULFILMENT 5 min → `STUCK`; APPROVE waiting 4 h → alert P2; stuck past the pivot 5 min → alert P1; R2 `maxRefundCalls` = 5, `STUCK` at 7 gateway failures in a row (63 min); reply group `commerce.saga-replies`, DLQ after 5 tries (`kafkax.MaxTries`); deadline job queue `saga.deadline`, dedupe `saga:<id>:<step>:<attempts>`; step key `<sagaId>:<step>:<action>`; invariant "PAID > 10 min and not past `FULFIL`"; k6 gate: hold p95, hold p99 and IPN apply p95 within 5 % of the baseline on the same host.
- New names (document in `.env.example` + `docs/system/operations.md`): env `SAGA_CUTOFF` (RFC 3339; empty = dark), `MOCK_GATEWAY_URL`, `MOCK_GATEWAY_ADDR`, `MOCK_GATEWAY_DATA`; bench switches `SKIP_BUILD`, `BIN_DIR`; topic `dticket.commerce.fulfilment.v1`; DLQ topic `dticket.dlq.commerce.saga-replies.v1`; headers `dt-vertical`, `dt-idempotency-key`; flags `commerce -backfill-sagas`, `ticketing -backfill-fulfilment -since <RFC 3339>`; column `commerce.refund.call_budget`.
- Known timing-flaky tests — rerun once alone before investigating, do not change them here: `ratelimit TestRateLimitFailOpen`, `wr/pg` `paidReleases` / `TestTicketWriter/keeps_rows_while_PG_is_down`, `orders TestOrders/W14`, Kafka topic readiness in `kafkax` (`TestEnsureTopicsIdempotent`) and `tickets`, `outboxrelay TestRelayBrokerRejectionSplitsBeforeParking`.
- Commit message: `GO-API-149 <type>(<scope>): <description>` + blank line + `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`. Do not push.

## Execution notes for the controller

Implementer tier per task (cheap = transcription / 1–2 files; standard = multi-file integration; capable = design judgment or money / stock correctness):

1 cheap · 2 standard · 3 standard · 4 capable · 5 capable · 6 standard · 7 standard · 8 standard · 9 capable · 10 capable · 11 capable · 12 capable · 13 standard · 14 capable · 15 capable · 16 standard · 17 capable · 18 standard · 19 cheap · 20 cheap · 21 capable

Two controller windows (R1). In both, the implementer hands back at the named step, works only on compose project `dticket` (the bench stack) inside the window, and ends with `bash tools/loadtest/wr/stop-stack.sh` (a compose `stop`, never `down`) before saying the window can close.

| Window | Task / step | Controller opens with | Controller closes with |
|---|---|---|---|
| Baseline | Task 1, Step 5 | `pnpm full:down` (a compose `stop` of `dticket-full`) | `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full start` |
| Gate | Task 19, Step 2 | `pnpm full:down` | `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full start` |

Never close a window with `pnpm full:up` / `pnpm full:up:scale`: they rebuild the live stack from the branch, migrate the live databases and add `mock-gateway`. The baseline window may be opened at any time after Task 1 Step 3 (the base binaries exist from then on); no other task waits for it. Task 18's throwaway project `dticket-saga` needs no window.

## Review Focus

1. **Bookkeeping aborts the money transaction** — a non-infrastructure SQL error inside `Advance` poisons the transaction recording a capture, or is swallowed without a trace. Pinned by `TestAdvanceSQLErrorKeepsDomainTx`, `TestAdvanceErrorClasses` (Task 5) and `TestApplyCommitsOnUnexpectedSaga` (Task 11).
2. **The reopen, its undo, and the refund that closes a purchase** — late capture moves `COMPENSATED` → `RUNNING, FULFIL`; a full refund before fulfilment moves `FULFIL` → `COMPENSATED` and a late reply must not reopen it. Pinned by `TestLateCaptureReopensSaga`, `TestLateReviveConflictKeepsCompensated` (Task 11), `TestFullRefundBeforeFulfilmentCompensatesPurchase` (Task 10) and `TestLateCompletedDoesNotReopen` (Task 12).
3. **Timers versus job dedupe and stale claims** — a re-armed deadline or a second staff retry with the same dedupe key is silently dropped for 7 days; a timer of a previous attempt fires after a retry. Pinned by `TestRearmedDeadlineNotSwallowed`, `TestStaleDeadlineIsNoOp` (Task 13) and `TestSecondStaffRetryIsNotSwallowed` (Task 15).
4. **A second payout** — pod death between the gateway's answer and our commit; a staff retry calling without `QueryRefund`; a staff resolve while the worker may still succeed. Pinned by `TestRefundRecallAfterCrashRefundsOnce` (Task 17), `TestStaffRetryQueriesBeforeCalling` and `TestResolveStuckRefundRefused` (Task 15).
5. **Introduction on live data** — the reply backlog of pre-cutoff orders, rows left stale by pre-saga pods, a retry command acted on by another group. Pinned by `TestPreCutoffIsAlwaysSilent` (Task 5), `TestCutoffMatrix` and `TestCutoffBoundary` (Task 9), `TestReplyCutoffMatrix` (Task 12), `TestRepliesBeforeBackfillThenSweep`, `TestBackfillLeavesLiveRowsUntouched` and `TestBackfillLeavesNoPreCutoffStuck` (Task 14), `TestOtherGroupsIgnoreFulfilmentCommands` (Task 6), `TestDarkWithoutCutoff` (Task 9).

---

### Task 1: k6 tooling, base binaries and the baseline

Adds nothing to production code. Everything except Step 5 needs no window.

**Files:**
- Modify: `tools/loadtest/wr/checkout.js` (the `ipn` request near line 149), `tools/loadtest/wr/run-stack.sh` (line 48 build; `start_go` line 65), `tools/loadtest/wr/README.md`.
- Create: `docs/benchmarks/2026-12-10-pre-saga-baseline.md`; uncommitted `.dev/saga/base-bin/{queue,identity,catalog,commerce,ticketing,notification}`.

**Interfaces:** Produces: k6 trend `checkout_ipn_ms` (duration of `POST /v1/payments/mock/ipn` answers with status 200). `run-stack.sh` switches: `SKIP_BUILD=1` skips the `go build` of line 48; `BIN_DIR` (default `$ROOT/backend/bin`) is the directory `start_go` runs binaries from. Baseline medians `HOLD_P95_BASE`, `HOLD_P99_BASE`, `IPN_P95_BASE` for Task 19.

- [ ] **Step 1: Trend.** `const ipnMs = new Trend('checkout_ipn_ms', true);` and `if (ipn.status === 200) ipnMs.add(ipn.timings.duration);`. No threshold. `node --check tools/loadtest/wr/checkout.js`.
- [ ] **Step 2: Switches.** In `run-stack.sh`: wrap line 48 in `if [[ -z "${SKIP_BUILD:-}" ]]`; `start_go` uses `"${BIN_DIR:-$ROOT/backend/bin}/$bin"`. `bash -n tools/loadtest/wr/run-stack.sh`; `node --test tools/loadtest/wr/stack-lib.test.mjs` still green.
- [ ] **Step 3: Base binaries** (on `4d9d0a7` + Steps 1–2, before any other task of this plan is merged into the working tree): `cd backend && go build -o ../.dev/saga/base-bin/ ./cmd/queue ./cmd/identity ./cmd/catalog ./cmd/commerce ./cmd/ticketing ./cmd/notification`. These are "base" for every later A/B (they run unchanged on the additive schema of later tasks).
- [ ] **Step 4: Commit the tooling** — `git add tools/loadtest/wr/checkout.js tools/loadtest/wr/run-stack.sh tools/loadtest/wr/README.md` → `GO-API-149 test(loadtest): IPN apply latency trend; SKIP_BUILD and BIN_DIR for A/B runs`. Later tasks do not wait for Step 5.
- [ ] **Step 5: STOP and hand back to the controller for the window (R1).** Inside the window only: `SKIP_BUILD=1 BIN_DIR=$PWD/.dev/saga/base-bin bash tools/loadtest/wr/run-stack.sh`; three times `CAPACITY=1000 RUN_TAG=pre-saga pnpm load wr-checkout --summary-trend-stats "avg,p(95),p(99)"`; `bash tools/loadtest/wr/stop-stack.sh` (compose `stop`). Read `metrics.checkout_hold_ms["p(95)"]`, `["p(99)"]`, `metrics.checkout_ipn_ms["p(95)"]` from each `results/checkout-*-pre-saga.summary.json`; a run that did not sell 1 000 with empty invariants (`analysis.json`) is discarded and repeated. Tell the controller the window can close.
- [ ] **Step 6: Record and commit.** The benchmark file holds host, commit, the three runs, the three medians, the commands. `git add docs/benchmarks/2026-12-10-pre-saga-baseline.md` → `GO-API-149 docs(benchmarks): pre-saga checkout baseline`.

### Task 2: `outbox.headers` — carrier of `dt-idempotency-key` and `dt-vertical`

**Files:**
- Create: `backend/migrations/commerce/00004_outbox_headers.sql`, `backend/migrations/{identity,catalog,waitingroom,ticketing,notification}/00002_outbox_headers.sql`.
- Modify: `backend/internal/platform/kafkax/headers.go`, `backend/internal/outbox/outbox.go`, `backend/internal/platform/outboxrelay/relay.go` (the batch `SELECT`, `row`, `message` at line 457), `backend/internal/outbox/addafterlock_test.go` (recognise `AddWith` as a call site).
- Test: `backend/internal/outbox/outbox_int_test.go`, `backend/internal/platform/outboxrelay/relay_int_test.go`, `backend/internal/platform/kafkax/kafkax_test.go`, `backend/migrations/bootstrap_int_test.go`.

**Interfaces:**
- Produces: `kafkax.HeaderVertical = "dt-vertical"`, `kafkax.HeaderIdempotencyKey = "dt-idempotency-key"`, `kafkax.OutboxHeaderAllowed(name string) bool` (true for exactly those two).
- Produces: `outbox.AddWith(ctx context.Context, tx pgx.Tx, aggregate, key, typ string, payload any, headers map[string]string) error` — nil / empty `headers` writes NULL; a name outside the allow-list or an empty value is an error (nothing inserted). `Add` and `AddID` are unchanged.
- DDL (each chain): `ALTER TABLE <svc>.outbox ADD COLUMN headers jsonb;` Down: `ALTER TABLE <svc>.outbox DROP COLUMN headers;`

- [ ] **Step 1: Failing tests.** `TestOutboxHeaderAllowed` (unit): the two names true; `dt-event-id`, `traceparent`, `x` false. `TestAddWithStoresHeaders` (int): both headers stored; `Add` → `headers IS NULL`; `AddWith(…, {"dt-event-id":"x"})` → error and no row. `TestRelayCopiesAllowedHeaders` (int): a row with both headers → the record carries both and all fixed headers unchanged; a row whose `headers` was written by SQL as `{"dt-event-id":"forged","x-a":"b","dt-vertical":"merch"}` → record has `dt-vertical=merch`, its real `dt-event-id`, no `x-a`, one ERROR log naming the refused keys. `TestOutboxHeadersColumnEverywhere` (int, `StartServiceDBs`): every service database has `outbox.headers` `jsonb`, nullable.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/platform/kafkax/ -run OutboxHeader && go test -tags int ./internal/outbox/ ./internal/platform/outboxrelay/ ./migrations/ -run 'AddWith|RelayCopies|HeadersColumn'`.
- [ ] **Step 3: Implement.** The relay copies allow-listed keys after the fixed set is built (a fixed header always wins). `TestOutboxAddAfterLock`'s scanner treats `outbox.AddWith` exactly like `Add`.
- [ ] **Step 4: Run, expect PASS** — Step 2, then `go test ./... && go test -tags int ./migrations/... ./internal/outbox/ ./internal/platform/outboxrelay/`.
- [ ] **Step 5: Commit** — `git add backend/migrations/*/0000[24]_outbox_headers.sql backend/internal/platform/kafkax backend/internal/outbox backend/internal/platform/outboxrelay backend/migrations/bootstrap_int_test.go` → `GO-API-149 feat(outbox): headers column and AddWith; the relay copies dt-vertical and dt-idempotency-key`.

### Task 3: Topic, routes and schemas of replies and commands

Deploy rule recorded here and in the runbook (Task 20): the topic table must be applied (`kafkatopics ensure`) **before** any image of Task 6 or 7 runs — topics are never auto-created, and a reply row on a missing topic parks and blocks that order's later rows (`relay.go:323`), i.e. its `tickets.issued`.

**Files:**
- Create: `proto/dticket/events/v1/fulfilment.proto`; regenerate `backend/gen/dticket/events/v1/` (`cd backend && make proto`).
- Modify: `backend/internal/platform/kafkax/topics.go` (`Topics`, `DLQGroups`), `backend/internal/platform/outboxrelay/routes.go`, `docs/system/architecture.md` (topic and group tables).
- Test: `backend/internal/platform/kafkax/kafkax_test.go`, `backend/internal/platform/outboxrelay/` (routes unit test), `backend/internal/eventlog/` (decode test).

**Interfaces (exact):**
```proto
// fulfilment.proto, package dticket.events.v1
message FulfilmentReply {   // fulfilment.completed | failed | reverted | revert_refused, key = order_id
  string order_id = 1;
  repeated string line_ids = 2;   // order item ids the reply covers
  string reason = 3;              // failed / revert_refused only; an id or code, never PII
}
message FulfilmentCommand { // fulfilment.requested | fulfilment.revert_requested on dticket.commerce.order.v1
  string order_id = 1;
  repeated string line_ids = 2;   // empty = every line of the order
  int32 attempt = 3;              // saga.attempts after the retry
  string refund_kind = 4;         // revert_requested only (C11)
}
```
- `outboxrelay.TopicFulfilment = "dticket.commerce.fulfilment.v1"`, `outboxrelay.TopicEmail = "dticket.notification.email.v1"`.
- `TicketingRoutes` += the four `fulfilment.{completed,failed,reverted,revert_refused}` → `TopicFulfilment`. `CommerceRoutes` += `fulfilment.requested`, `fulfilment.revert_requested` → `TopicOrder`. New `NotificationRoutes = {"email.sent": TopicEmail, "email.failed": TopicEmail}`. `Schemas` += the four replies → `FulfilmentReply`, the two commands → `FulfilmentCommand`.
- `kafkax.Topics` += `{Name: "dticket.commerce.fulfilment.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek}`; `kafkax.DLQGroups` += `"commerce.saga-replies"`.

- [ ] **Step 1: Failing tests.** `TestTopicsHaveFulfilment`: 3 / 6 partitions, `cleanup.policy=delete`, `retention.ms=604800000`; `DLQTopic("commerce.saga-replies")` is in `Topics`. `TestRoutesOfSagaEvents`: the eight types route as above, each has a `Schemas` entry; no type is routed by two services to different topics. `TestEventlogDecodesFulfilment`: `eventlog.Topics()` contains the topic and a `fulfilment.completed` record decodes.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/platform/kafkax/ ./internal/platform/outboxrelay/ ./internal/eventlog/ -run 'Fulfilment|SagaEvents'`.
- [ ] **Step 3: Implement**; `make proto && make proto-check` (additions only).
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./...`; `pnpm k8s:validate`.
- [ ] **Step 5: Commit** — `git add proto/dticket/events/v1/fulfilment.proto backend/gen backend/internal/platform/kafkax backend/internal/platform/outboxrelay backend/internal/eventlog docs/system/architecture.md` → `GO-API-149 feat(kafka): fulfilment topic, saga reply DLQ group, routes and schemas`.

### Task 4: `commerce.saga` schema and the pure core

**Files:**
- Create: `backend/migrations/commerce/00005_saga.sql`; `backend/internal/saga/{saga.go,definition.go,advance.go,testing.go}`; `backend/internal/saga/{ddl_test.go,advance_test.go}`.
- Modify: `backend/internal/archtest/archtest.go` (`Owner`: `"internal/saga": Shared`).

**Interfaces (exact; later tasks rely on every name):**
```go
package saga

type Kind string       // KindPurchase Kind = "purchase"; KindRefund Kind = "refund";   Kinds []Kind
type State string      // Running State = "RUNNING"; Stuck State = "STUCK"; WaitingHuman State = "WAITING_HUMAN"; Completed State = "COMPLETED"; Compensated State = "COMPENSATED";   States []State
type Action string     // Execute Action = "execute"; Compensate Action = "compensate";   Actions []Action
type StepStatus string // StepStarted StepStatus = "STARTED"; StepDone StepStatus = "DONE"; StepFailed StepStatus = "FAILED";   StepStatuses []StepStatus
type Step string       // declared by the definitions
type Trigger string    // declared by the definitions, plus:
const ( TrigDeadline Trigger = "deadline"; TrigRetry Trigger = "staff_retry"; TrigResolve Trigger = "staff_resolve"; TrigReconcile Trigger = "reconcile" )

func ID(kind Kind, key string) string                               // uuid.NewSHA1(namespace, kind + ":" + key); namespace = uuid.MustParse("6f1d5b0a-9c1e-5e0b-8a55-64a1c0de5a9a")
func StepKey(sagaID string, s Step, a Action) string                // "<sagaId>:<step>:<action>"
func ParseStepKey(k string) (sagaID string, s Step, a Action, ok bool)

type Row struct {
	ID string; Kind Kind; Key, Vertical string; ParentID *string
	State State; Step Step; PastPivot, Degraded bool
	DeadlineAt *time.Time; Attempts int; LastError *string
	CreatedAt, UpdatedAt time.Time; FinishedAt *time.Time
}
type StepRow struct {
	Step Step; Action Action; Status StepStatus; StepKey string
	ReplyEventID, Actor, Note *string; Attempts int; StartedAt time.Time; FinishedAt *time.Time
}
// Domain is what a definition needs of its domain row, as the caller's transaction has just written it.
type Domain struct {
	Key       string          // orderId (purchase) / refund id (refund)
	ParentKey string          // refund: its orderId; purchase: ""
	Vertical  string
	Status    string          // order_status / refund_status AFTER the caller's write
	CreatedAt time.Time       // created_at of the saga's OWN domain row as stored by the database: the order (purchase) / the refund (refund)
	PaidAt    *time.Time      // paid_at of the ORDER as stored by the database; nil = never paid
	Facts     map[string]bool // definition-specific: "hasAttempt", "hasBuyerEmail", "appliesToOrder", "stalled"
}
type StepWrite struct{ Step Step; Status StepStatus }   // a reply's saga_step row
type Event struct {
	Kind Kind; Trigger Trigger; Domain Domain
	Ensure bool                             // set by the engine when it creates a missing parent: bypasses the gate of rule 1
	Reason string                           // compensation reason label, or last_error of STUCK / WAITING_HUMAN
	Reply *StepWrite                        // written by Advance after the saga row exists (R8); nil for non-replies
	ReplyEventID, Actor, Note string        // recorded on the saga_step row the event writes
}
type Pos struct{ State State; Step Step }     // Step "" in a From = any step
type Target struct {
	State State; Step Step                    // "" = keep
	Pivot  bool                               // sets past_pivot
	Done   []Step                             // saga_step (step, execute) rows written DONE by this transition
	Flag   *bool                              // sets degraded
}
type Transition struct{ From []Pos; Missing bool; Trigger Trigger; To Target; NoOp bool }
type Reply struct{ Step Step; Status StepStatus; Trigger Trigger }
type Definition struct {
	Kind        Kind
	Parent      Kind                                                       // "" = none
	Transitions []Transition
	Remote      func(s Step, vertical string) (deadline time.Duration, ok bool) // steps another service executes
	Replies     map[string]Reply                                           // reply event type → what it means
	Implied     func(d Domain, steps []StepRow, cutoff time.Time) (p Pos, pastPivot bool) // state the domain row implies
	Load        func(ctx context.Context, tx pgx.Tx, key string) (Domain, error) // LockOrder, then read the domain row; ErrNoDomain
	Retry       func(ctx context.Context, r Row, actor string) error       // staff hooks: own their transaction (Task 15)
	Resolve     func(ctx context.Context, r Row, actor, note string) error
	After       func(ctx context.Context, tx pgx.Tx, e *Engine, before *Row, after Row, ev Event) error // optional; called by Advance inside its savepoint after the writes (Task 5 implements the call, Task 13 uses it)
}
func (d Definition) Validate() error
func InScope(d Domain, cutoff time.Time) bool   // the Cutoff matrix predicate: !d.CreatedAt.Before(cutoff) || (d.PaidAt != nil && !d.PaidAt.Before(cutoff))
var ErrNoDomain = errors.New("saga: no domain row")

type Decision struct {
	Next       Row    // the row to write
	Insert     bool   // there was no row
	Changed    bool   // false: write nothing at all
	Unexpected bool   // unlisted (state, step, trigger) or missing row — only for an order created at/after the cutoff
	From       string // "<STATE>/<STEP>" or "missing": the metric label
	Start      Step   // remote step entered: its saga_step row goes STARTED and its deadline is armed ("" = none)
	Done       []Step
	Compensated bool  // this transition entered COMPENSATED
}
func advance(def Definition, cur *Row, steps []StepRow, ev Event, cutoff, now time.Time) Decision
func AdvanceForTest(def Definition, cur *Row, steps []StepRow, ev Event, cutoff, now time.Time) Decision // testing.go: one-line wrapper for the definitions' table tests
```
Rules of `advance` (the algorithm the signature does not determine):
0. `ev.Reply != nil` → first merge it into `steps` in memory (status of that `(step, execute)` row; a `DONE` row is never moved back to `FAILED`).
1. **Gate (Cutoff matrix):** `cur == nil && !InScope(ev.Domain, cutoff)` and the trigger is not `TrigReconcile` and `!ev.Ensure` → `Changed = false`, nothing else. Otherwise find the first transition with `Trigger == ev.Trigger` and (`cur == nil && Missing`, or `cur` matches a `From`). `NoOp` → `Changed = false` (a `Reply` step write still happens, Task 5).
2. Found → `Next` = `cur` (or a new row: `ID(kind,key)`, `Kind`, `Key`, `Vertical`, `ParentID = ID(def.Parent, ParentKey)` when `Parent != ""`) with `To` applied. Not found → `Next` position = `def.Implied(ev.Domain, steps, cutoff)`. Then: when `ev.Domain.CreatedAt.Before(cutoff)` **or** the trigger is `TrigReconcile` → silent (`Unexpected = false`, `LastError` untouched); else `Unexpected = true`, `Next.LastError = "unexpected <From> on <trigger>"`. (A missing row that passed the gate and has a `Missing` transition for the trigger is simply inserted.)
3. Convergence: while `Next` is `Running` or `Stuck` at a step whose `(step, execute)` row in `steps` is `DONE` and a `Reply` of that step with `StepDone` exists, apply that reply's transition.
4. `TrigRetry` → `Next.Attempts++`, always (remote or local step). `Running` at a step with `def.Remote(step, vertical)` ok, entered in this call (position changed, row inserted, or trigger is `TrigRetry`) → `Start = step`, `Next.DeadlineAt = now + deadline`. Leaving such a step → `DeadlineAt = nil`.
5. `Completed` / `Compensated` → `FinishedAt = now` (kept if already set), `DeadlineAt = nil`; any other state → `FinishedAt = nil` (this is what reopens a saga).
6. `Changed` is false when `Next` equals `cur` in every stored field and `Done` / `Start` are empty.

DDL: copy the two `CREATE TABLE` statements and the index from spec §10.4 verbatim into `00005_saga.sql` (`commerce.saga`, `commerce.saga_step`), plus `ALTER TABLE commerce.refund ADD COLUMN call_budget int NOT NULL DEFAULT 5;`. Down: `ALTER TABLE commerce.refund DROP COLUMN call_budget; DROP TABLE commerce.saga_step; DROP TABLE commerce.saga;`. No `GRANT` (the baseline's default privileges cover new tables, `00001_baseline.sql:986`).

- [ ] **Step 1: Failing tests** (no Docker, except the last). `TestDDLMatchesConstants`: parse `commerce.FS` file `00005_saga.sql`, extract the `IN (…)` lists of the four CHECKs (`kind`, `state`, `action`, `status`), require them equal as sets to `Kinds`, `States`, `Actions`, `StepStatuses`. `TestIDIsStable` (same input same id; differs by kind; UUID version 5). `TestStepKeyRoundTrip`. `TestValidate`: a `To.State` outside `States`, a `Reply` naming a step no transition mentions, a `Reply` whose trigger no transition lists, or two transitions with the same (From, Trigger) → error. `TestAdvanceRules` — table-driven over a fixture definition `(A → B(remote, 5m) → done)`: listed transition; `NoOp`; unlisted, order after the cutoff → `Unexpected`, position from `Implied`, `LastError` set; unlisted, domain row created **before** the cutoff, row present → position from `Implied`, not `Unexpected`, `LastError` nil; missing row, out of scope → `Changed = false`, no insert (the gate); missing row, created before but paid at/after the cutoff → `Insert`, silent; missing row, out of scope, `ev.Ensure` → `Insert`, silent; missing row created after → `Insert`, `Unexpected`; `TestInScope` — created == cutoff → true, one microsecond earlier → false, earlier but paid == cutoff → true; `TrigReconcile` after the cutoff → implied position, silent; entering the remote step (by transition and by insert) sets `Start` and `DeadlineAt = now+5m`; `TrigRetry` increments `Attempts` at a remote **and** at a local step; terminal sets `FinishedAt`; leaving terminal clears it; `ev.Reply` `DONE` for a step not yet reached → `Changed` false for the row, and a later pivot trigger converges to terminal in that call; a repeated reply on a terminal saga → `Changed = false`. `TestAdvanceConvergesProperty` (`testing/quick`, 500 iterations): random sequences of the fixture's triggers with replies duplicated and reordered, feeding `advance` its own output → final position equals that of the de-duplicated sequence with replies last. `TestSagaTablesGranted` (int): after `UpService(commerce)`, `has_table_privilege('svc_commerce', 'commerce.saga', 'SELECT,INSERT,UPDATE')` and the same for `commerce.saga_step`; `refund.call_budget` defaults to 5.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/saga/`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — `go test ./internal/saga/ ./internal/archtest/ && go test -tags int ./internal/saga/ ./migrations/... -run 'Granted|Isolat|ReplicaIdentity|Composable'`.
- [ ] **Step 5: Commit** — `git add backend/migrations/commerce/00005_saga.sql backend/internal/saga backend/internal/archtest/archtest.go` → `GO-API-149 feat(saga): commerce.saga tables and the pure advance function`.

### Task 5: Engine — store, `Advance`, `SAGA_CUTOFF`

**Files:**
- Create: `backend/internal/saga/{engine.go,store.go,metrics.go}`, `backend/internal/saga/engine_int_test.go`.
- Modify: `backend/internal/api/config.go` (+ `config_test.go`), `.env.example` (name and comment only), `deploy/k8s/base/commerce/configmap.yaml` (`SAGA_CUTOFF: ""`), `docker-compose.yml` (commerce: `SAGA_CUTOFF: ${SAGA_CUTOFF:-}`).

**Interfaces:**
- Consumes: Task 4 types, `jobs.Enqueue`.
- Produces:
```go
type Options struct{ Cutoff time.Time; Log *slog.Logger; Now func() time.Time }
func New(o Options) *Engine                      // o.Cutoff.IsZero() → nil (dark)
func (e *Engine) Register(d Definition)          // panics when d.Validate() fails or the kind is registered twice
func (e *Engine) Enabled() bool                  // false on nil
func (e *Engine) Cutoff() time.Time
func (e *Engine) Advance(ctx context.Context, tx pgx.Tx, ev Event) error   // nil receiver: returns nil, touches nothing; never reads the clock for the cutoff (R11)
type Querier interface { QueryRow(context.Context, string, ...any) pgx.Row; Query(context.Context, string, ...any) (pgx.Rows, error) }
var ErrNotFound = errors.New("saga: not found")
func Get(ctx context.Context, q Querier, id string) (Row, []StepRow, error) // ErrNotFound
func Exists(ctx context.Context, q Querier, id string) (bool, error)
const QueueDeadline = "saga.deadline"
func DeadlineDedupe(id string, s Step, attempts int) string                  // "saga:<id>:<step>:<attempts>"
```
- `api.Config.SagaCutoff time.Time` from `SAGA_CUTOFF` (RFC 3339, past or future; empty → zero; anything else → config error naming the variable).
- Metrics (registered once, `platform/metrics.Registry()`): counter `dticket_saga_unexpected_total{kind,from,trigger}`, counter `dticket_saga_compensations_total{kind,reason}`, histogram `dticket_saga_step_seconds{kind,step}` (observed when a `saga_step` row goes `DONE`, `finished_at − started_at`).

`Advance` algorithm (round-trip budget of Global Constraints; raw `SAVEPOINT saga_adv` statements inside pgx batches, not `tx.Begin`):
- **Create fast path** — the trigger's only transitions are `Missing`, the definition has no parent and `InScope(ev.Domain, cutoff)` (out of scope: return nil at once, zero round trips): one batch `SAVEPOINT saga_adv; INSERT INTO saga … ON CONFLICT (id) DO NOTHING; RELEASE SAVEPOINT saga_adv`. Zero rows inserted → fall through to the general path.
- **General path** — batch 1: `SAVEPOINT saga_adv; SELECT … FROM saga WHERE id = $1 FOR NO KEY UPDATE` and, only when `needsSteps[trigger]` (computed at `Register`: some transition of the trigger sets `Pivot`, has a `From` at/after a pivot-setting target, or the event is a reply / `TrigDeadline` / `TrigRetry` / `TrigResolve` / `TrigReconcile`), `SELECT … FROM saga_step WHERE saga_id = $1`. With a parent: batch 1 selects **the parent row first, then the child row**, both `FOR NO KEY UPDATE` (one lock order for every path: child creation, R7's child-then-parent calls and the deadline handler all end up parent → child inside an `Advance`); a missing parent is created first through `parent.Load(ctx, tx, ParentKey)` (a re-lock of the order the caller holds) with `Event{Trigger: TrigReconcile, Ensure: true}` — at `parent.Implied`, silent. A gated event (rule 1) ends after batch 1 with only the `RELEASE`. Then `advance(…)`. Batch 2: insert or update the saga row (`updated_at = now()`); upsert `saga_step` rows — `ev.Reply` (status, `reply_event_id`, `finished_at`; never `DONE` → `FAILED`), `Done` (→ `DONE`, `finished_at`, `actor` / `note`), `Start` (→ `STARTED`, `attempts + 1`, `finished_at NULL`, `step_key = StepKey(id, step, Execute)`); for `Start` the job `jobs.Enqueue(…, QueueDeadline, DeadlineDedupe(id, step, Next.Attempts), {sagaId, step, attempts}, *Next.DeadlineAt)`; `RELEASE SAVEPOINT saga_adv`. `Changed == false` and no step write → batch 2 is only the `RELEASE`. `def.After` (when set) runs between the writes and the `RELEASE`.
- After: metrics; when `Unexpected`, `log.Error("saga: unexpected state", "alert", "P1", …)`; when a reply with `StepFailed` moved the saga to `WaitingHuman`, `log.Error("saga: remote step refused", "alert", "P1", "kind", …, "step", …, "reason", ev.Reason)`.
- **Errors (C16).** Propagate: context errors, non-`pgconn.PgError` errors, SQLSTATE classes `08`, `53`, `57`, `58`, `XX`, and codes `40P01`, `40001`, `55P03`. Swallow (classes `22`, `23`, `42`; a `23505` on `saga_pkey` / `saga_kind_key_key` from a racing first insert is retried once before it counts): `ROLLBACK TO SAVEPOINT saga_adv`; then one batch `SAVEPOINT saga_err; UPDATE saga SET last_error = left($2, 500), updated_at = now() WHERE id = $1; RELEASE SAVEPOINT saga_err` (its own failure is rolled back and ignored); P1 log; `unexpected_total{from="error"}`; return nil. Any other class: propagate.

- [ ] **Step 1: Failing tests** (`engine_int_test.go`, tag `int`, `testkit.StartPG`; a fixture definition whose `Load` reads a temp table). `TestNilEngineIsNoOp`. `TestGateWritesNothing` — domain row created before the cutoff, never paid, no saga row: every trigger of the fixture returns nil and `saga` stays empty; the engine's `Now` set to before **and** after the cutoff gives the same result (the clock is not consulted). `TestAdvanceInsertsAndUpdates`: created → row at the first step; a second trigger updates the same row; `saga_step` empty before the pivot, no `saga.deadline` job. `TestAdvanceArmsDeadline`: entering the remote step writes its `saga_step` `STARTED` with `step_key = "<id>:<STEP>:execute"` and one job with dedupe `saga:<id>:<STEP>:0` at `deadline_at`. `TestPreCutoffIsAlwaysSilent` — domain row created before the cutoff: (a) no saga row but paid at the cutoff, mid-table trigger → row at the implied position; (b) row present at a position the trigger does not list → row moved to the implied position; in both `last_error IS NULL`, `dticket_saga_unexpected_total` unchanged, no ERROR log. `TestPostCutoffMissingRowIsUnexpected` → row created, `last_error` set, counter +1 `from="missing"`, one ERROR log `alert=P1`, `Advance` returned nil. `TestAdvanceSQLErrorKeepsDomainTx`: the caller's tx inserts a domain row, a `BEFORE UPDATE` trigger on `saga` raises `23514` for one marked row → `Advance` returns nil, the caller commits, the domain row is there, the saga row keeps its old position **and has `last_error` set** (the trigger lets a `last_error`-only update pass), counter `from="error"` +1. `TestAdvanceErrorClasses` (unit over the classifier): `08006`, `53300`, `57014`, `57P01`, `58030`, `XX000`, `40P01`, `40001`, `55P03`, `context.Canceled`, `io.ErrUnexpectedEOF` → propagate; `22001`, `23503`, `23514`, `42703` → swallow. `TestAdvancePropagatesLockTimeout`: another connection holds the saga row, `lock_timeout = '100ms'` → error with `pgerr.Code == "55P03"`. `TestChildEnsuresParent`: a child `Advance` (child created after the cutoff, parent's order from before it, never paid) creates both, the parent silently; by statement trace the parent row is locked before the child row. `TestChildInsertDoesNotBlockParentLock`: a transaction that inserted a child (uncommitted) does not block another connection's `SELECT … FOR NO KEY UPDATE` of the parent row (it would block `FOR UPDATE`). `TestConcurrentFirstAdvance`: 8 goroutines, one row, no error. `TestAfterHookRunsInsideSavepoint`: an `After` that returns a `23`-class error → saga row unchanged, domain tx commits. `TestRoundTrips` (a `pgx.BatchTracer` + `QueryTracer` on the test pool): created = 1 batch, 0 single statements; a pre-pivot update = 2 batches and no `saga_step` statement in either; the pivot = 2 batches, the first containing the `saga_step` SELECT. `TestLoadConfigSagaCutoff` (unit): empty → zero; past and future timestamps parsed; `tomorrow` → error mentioning `SAGA_CUTOFF`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/api/ -run SagaCutoff && go test -tags int ./internal/saga/`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && pnpm k8s:validate`.
- [ ] **Step 5: Commit** — `git add backend/internal/saga backend/internal/api/config.go backend/internal/api/config_test.go .env.example deploy/k8s/base/commerce/configmap.yaml docker-compose.yml` → `GO-API-149 feat(saga): engine with savepointed batched Advance, cutoff rule and SAGA_CUTOFF`.

### Task 6: Ticketing answers — replies and retry commands

Introduction step 2 (§10.4): harmless without a consumer **once the topic exists** (Task 3 deploy rule). No ticketing schema change beyond Task 2.

**Files:**
- Modify: `backend/internal/tickets/consumer.go`, `snapshot.go` (`acceptPaid`), `issue.go`, `void.go`.
- Create: `backend/internal/tickets/fulfilment.go`; tests `backend/internal/tickets/fulfilment_int_test.go`.
- Modify: `backend/internal/outbox/addafterlock_test.go` (`golden`: the new call sites under `lockOrderState`; `unlocked`: the two `ORDER_UNKNOWN` sites below, reason "ticketing has no row and no other event of this order"), `backend/internal/wr/adapters/` (test only).

**Interfaces:**
- Consumes: `outbox.AddWith`, `kafkax.HeaderIdempotencyKey`, `kafkax.HeaderVertical`, `eventsv1.FulfilmentReply`, `eventsv1.FulfilmentCommand`.
- Produces (package `tickets`):
  - `const Vertical = "ticketing"`.
  - `issueJob{OrderID string; StepKey string "stepKey,omitempty"; Attempt int "attempt,omitempty"; Requested bool "requested,omitempty"}`; dedupe key `tickets.issue:<orderId>` (first, unchanged) or `tickets.issue:<orderId>:r<attempt>` (a requested retry).
  - `acceptPaid(ctx, tx, schema string, snap *eventsv1.OrderSnapshot, v Version, stepKey string, now time.Time, log *slog.Logger) error` (one new parameter, from the record's `dt-idempotency-key`; any other caller passes `""`).
  - `emitFulfilment(ctx context.Context, tx pgx.Tx, typ, orderID string, lineIDs []string, reason, stepKey string) error` — `outbox.AddWith(ctx, tx, "fulfilment", orderID, typ, …, {dt-vertical: "ticketing", dt-idempotency-key: stepKey when not empty})`.
  - `voidTickets(…) (voided, kept int, err error)` — `kept` = `CHECKED_IN` tickets left as they are (reason ≠ `SHOW_CANCELLED`). `VoidOrderTickets` keeps its two results.
- Behaviour:
  - `issue()`: after its tickets exist (created > 0, **or** `Requested`), same tx: `fulfilment.completed` with the order's item ids and the job's `StepKey`. `Requested` and the order not issuable → `fulfilment.failed` reason `ORDER_NOT_ISSUABLE:<status>`. Undecodable snapshot → `fulfilment.failed` reason `SNAPSHOT_UNDECODABLE`. A first (not requested) run on a non-issuable order still writes nothing (R7 closes that purchase saga from the refund side).
  - `HandleIssue`: when the issue tx returned an error and the job row of this dedupe key has `attempts >= max_attempts` (the pattern of `payments.refundStalled`), a second tx emits `fulfilment.failed` with reason `NO_SIGNING_KEY` (`errNoSigner`), `ORDER_UNKNOWN` (`errNotYet`; **no `order_state` row exists, so this one is written without a lock** — the `unlocked` entry), else `ISSUE_FAILED` (under `lockOrderState`).
  - Consumer, `order.refunded` / `order.partially_refunded`: after `voidTickets`, `kept == 0` → `fulfilment.reverted` (also when nothing was voided because the order was never issued — R7), else `fulfilment.revert_refused` reason `CHECKED_IN`; line ids = the event's `orderItemIds` (all items when empty); step key = the record's `dt-idempotency-key`. Skipped voids (`skipVoid != ""`) emit `fulfilment.revert_refused` reason `PAYLOAD`.
  - Consumer, `fulfilment.requested`: inbox, then enqueue `tickets.issue` with `Requested`, `Attempt`, `StepKey` (dedupe `…:r<attempt>`). `fulfilment.revert_requested`: inbox, `lockOrderState`, `voidTickets` with `voidReasonOf(refundKind)`, reply as above (already `VOID` → `reverted`); no `order_state` row → `fulfilment.revert_refused` reason `ORDER_UNKNOWN`, written without a lock (the second `unlocked` entry). Neither command touches `order_state`.

- [ ] **Step 1: Failing tests** (`fulfilment_int_test.go`, tag `int`). `TestIssueEmitsCompletedOnce`: `order.paid` with header `dt-idempotency-key: K` → tickets + one `tickets.issued` + one `fulfilment.completed` with `headers->>'dt-idempotency-key' = 'K'`, `headers->>'dt-vertical' = 'ticketing'`, `lineIds` = the item ids; the job run again → no second row. `TestIssueWithoutKey`. `TestRequestedRetryAnswersWithoutIssuingTwice`: after issue, `fulfilment.requested {attempt: 1}` with key `K` → a second `fulfilment.completed`, ticket count unchanged, no second `tickets.issued`; the command redelivered → nothing more. `TestRequestedRetryIssuesWhenMissing`. `TestRequestedRetryOfRefundedOrderFails` → `fulfilment.failed` reason `ORDER_NOT_ISSUABLE:REFUNDED`. `TestFailedOnLastAttempt`: no signer, job row forced to `attempts = max_attempts` → one `fulfilment.failed` reason `NO_SIGNING_KEY`. `TestUnknownOrderFailsWithoutLock`: `fulfilment.requested` for an order ticketing never saw, job forced to its last attempt → `fulfilment.failed` reason `ORDER_UNKNOWN`, no `order_state` row created. `TestRefundEmitsReverted` (kind `SALE_CANCELLED` → tickets `VOID`, `fulfilment.reverted`). `TestRefundOfUnissuedOrderAnswersReverted`: `order.paid` accepted, job not yet run, `order.refunded` → `fulfilment.reverted`, zero `ticket.voided`; the issue job then issues nothing and writes no reply. `TestRefundOfCheckedInIsRefused` (kind `CUSTOMER`, one `CHECKED_IN`) → `fulfilment.revert_refused` reason `CHECKED_IN`. `TestRevertRequestedAlreadyVoid` → `fulfilment.reverted`, no `ticket.voided`. `TestOtherGroupsIgnoreFulfilmentCommands` (unit, `wr/adapters`): `KafkaOrderSource.Handle` returns nil and pushes nothing for records of type `fulfilment.requested` and `fulfilment.revert_requested`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/tickets/ -run 'Completed|WithoutKey|Requested|Failed|Unknown|Revert|Refund.*Re'` and `go test ./internal/wr/adapters/ -run OtherGroupsIgnore`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — `go test ./... && go test -tags int ./internal/tickets/... ./internal/outbox/ ./internal/checkin/`.
- [ ] **Step 5: Commit** — `git add backend/internal/tickets backend/internal/outbox/addafterlock_test.go backend/internal/wr/adapters` → `GO-API-149 feat(ticketing): fulfilment replies and idempotent retry commands`.

### Task 7: Notification answers — `email.sent` / `email.failed`

**Files:**
- Modify: `backend/internal/mail/service.go` (`HandleSend` finishing writes), `backend/internal/notification/run.go` (`RunOptions`, relay), `backend/cmd/notification/main.go` (producer, health), `backend/internal/outbox/addafterlock_test.go`, `docs/system/operations.md` (jobs table: relay of notification; alert row `absent(dticket_outbox_oldest_pending_seconds{schema="notification"})`).
- Test: `backend/internal/mail/service_int_test.go` (create), `backend/cmd/notification/main_test.go`.

**Interfaces:**
- Consumes: `outbox.AddWith`, `outboxrelay.NotificationRoutes`.
- Produces: `notification.RunOptions.Producer *kafkax.Producer`, `.RelayHolder string` (as `tickets.RunOptions`); the relay runs with `Schema: notification.Schema`. Outbox rows `email.sent` / `email.failed`: aggregate `email`, key = the message's `order_id`, payload `{emailId, orderId, status, error}` (`eventsv1.EmailEvent`; `status` ∈ `SENT`, `LOGGED`, `FAILED`; `error` = the masked last error, `email.failed` only), header `dt-vertical: ticketing`.
- Each finishing write becomes one transaction: the existing conditional `UPDATE … WHERE id = $1 AND status = 'QUEUED'` and, only when it changed a row to a final status, the outbox row. A retryable failure writes no event.

- [ ] **Step 1: Failing tests.** `TestSendWritesEmailSent` (int): status `SENT`, one `email.sent` keyed by the order id; the job again → still one. `TestLoggedCountsAsSent` (`mail.LogSender` → `status: "LOGGED"`). `TestFailedAfterMaxAttempts` → exactly one `email.failed` (none on the first four). `TestPermanentFailureWritesFailedAtOnce`. `TestResendWritesSent` (a `FAILED` message resent by staff). `TestNotificationRelaysEmailEvents` (int, Kafka): `notification.Run` with a producer publishes the row to `dticket.notification.email.v1`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/mail/ ./internal/notification/... -run 'EmailSent|Logged|Failed|Resend|Relays'`.
- [ ] **Step 3: Implement.** `cmd/notification` builds the producer as `cmd/ticketing/main.go:208` does (`ClientID: "notification-outbox-relay"`, `platformhealth.Optional("kafka", producer.Ping)`).
- [ ] **Step 4: Run, expect PASS** — `go test ./... && go test -tags int ./internal/mail/ ./internal/notification/... ./internal/outbox/ && pnpm k8s:validate`.
- [ ] **Step 5: Commit** — `git add backend/internal/mail backend/internal/notification backend/cmd/notification backend/internal/outbox/addafterlock_test.go docs/system/operations.md` → `GO-API-149 feat(notification): email.sent and email.failed through its own outbox relay`.

### Task 8: Durable gateway mock (closes GO-API-117)

**Files:**
- Create: `backend/internal/payments/mockserver/{server.go,store.go,server_test.go}` (package `mockserver`: handler + file store, importable by tests of other packages), `backend/cmd/mockgateway/{main.go,main_test.go}` (env parsing + `ListenAndServe` only).
- Modify: `backend/internal/payments/mock.go`, `backend/internal/api/config.go` (`MockGatewayURL`), `backend/internal/commerce/app/app.go` (`paymentProviders`), `docker-compose.yml` (service `mock-gateway`, profile `full`, `build … args: { BIN: mockgateway }`, `image: dticket-mockgateway:local`, volume `mock-gateway:/data`, no published port; commerce: `MOCK_GATEWAY_URL: ${MOCK_GATEWAY_URL:-http://mock-gateway:4030}` and `depends_on: { mock-gateway: { condition: service_started } }`), `backend/internal/archtest/archtest.go` (`"cmd/mockgateway": Shared`), `e2e/scale/README.md` (its **manual** refund-count step reads the mock's `GET /calls` instead of grepping log lines; no spec code changes — the scale specs check the database only), `.env.example` (`# MOCK_GATEWAY_URL=` — commented, empty: host binaries of `pnpm dev` and the bench load this file and must stay in memory).
- Test: `backend/internal/payments/mock_remote_test.go` (unit), `backend/internal/payments/mock_remote_int_test.go` (tag `int`: the one test that needs Postgres).

**Interfaces:**
- `mockserver.New(dir, secret string) (http.Handler, error)` — the whole mock; Task 17 mounts it on `httptest`.
- Process `mockgateway`: env `MOCK_GATEWAY_ADDR` (default `:4030`), `MOCK_GATEWAY_DATA` (directory, required), `MOCK_SECRET` (required; every request carries `Authorization: Bearer <MOCK_SECRET>`), `APP_ENV` must be `development` or `test` (else exit 1). State = one JSON file `state.json`, replaced by write-temp + `fsync` + `rename` + directory `fsync` on every mutation, loaded at start.
- HTTP (JSON): `POST /result` `{ref, outcome, amount, txn, resultCode}` → 204; `POST /query` `{ref, amount}` → the stored result or `{outcome:"PENDING"}`; `POST /refund` `{refundRef, amount}` → `{status, permanent, providerRefundTxnId, resultCode}`; `POST /refund/query` `{refundRef}` → the stored refund or `{status:"NOT_FOUND"}`; `POST /script` `{refundRef, refund: [...], query: [...]}` (each list consumed one per call of its endpoint; exhausted → default behaviour); `GET /calls?refundRef=` → `{refund: n, refundQuery: n, log: ["refund","query",…]}` (the ordered call log of that reference); `GET /healthz`.
- `refund` script steps: `ok` store `SUCCEEDED` and answer it; `refuse` answer `FAILED, permanent=false`, nothing stored; `refuse_permanent` answer `FAILED, permanent=true`; `error` answer 500, nothing stored; `drop` **store `SUCCEEDED`, then answer 500**. `query` script steps: `error` answer 500; `ok` (default) answer the stored state. Every call is appended to the log before anything else.
- `payments.(*Mock).WithRemote(baseURL string) *Mock` — non-empty: `SetResult`, `Query`, `Refund`, `QueryRefund` go to the process (timeout `gatewayTimeout`; a transport error or 5xx is the provider error a real gateway would give). `SetResult` keeps its signature: a remote failure is logged at WARN and the IPN handler goes on to `Apply` (`handler.go:390`; the result is then unknown to a later `Query`, as with a real gateway that lost a notification). `payments.(*Mock).Script(refundRef string, refund, query []string)` — in memory or forwarded. `api.Config.MockGatewayURL` from `MOCK_GATEWAY_URL`: allowed only when `MOCK` is in `PAYMENT_METHODS`, must be an absolute http URL.

- [ ] **Step 1: Failing tests.** `TestStoreSurvivesRestart` (unit, `t.TempDir()`): refund `ok`, new store on the same directory → query `SUCCEEDED`, `/calls` refund = 1. `TestScriptDrop`: `/refund` 500, `/refund/query` `SUCCEEDED`. `TestScriptRefuseFiveTimes`. `TestScriptQueryError`: `query: ["error","error"]` → two 500s, then the stored state. `TestCallLogIsOrdered`: query, refund, query → `log == ["query","refund","query"]`. `TestRejectsWithoutSecret` → 401. `TestRefusesOutsideDev`. `TestMockRemoteDelegates` (`httptest.Server`): two `payments.Mock` with `WithRemote` share results and refunds. `TestSetResultRemoteDown` (unit): remote closed → `SetResult` returns, one WARN log. `TestSetResultRemoteDownDoesNotFailIPN` (**tag `int`**, `mock_remote_int_test.go`, fixtures of `handler_int_test.go`): with the remote closed a signed IPN still reaches `Apply` and the order is `PAID`. `TestLoadConfigMockGatewayURL`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./cmd/mockgateway/ ./internal/payments/... ./internal/api/ -run 'Store|Script|CallLog|Secret|OutsideDev|MockRemote|SetResultRemote|MockGatewayURL' && go test -tags int ./internal/payments/ -run SetResultRemoteDownDoesNotFailIPN`.
- [ ] **Step 3: Implement.** stdlib `net/http` only; `mockserver.New(dir, secret string) (http.Handler, error)`.
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go build ./cmd/mockgateway && docker compose --profile full config -q` (parse only).
- [ ] **Step 5: Commit** — `git add backend/cmd/mockgateway backend/internal/payments/mock.go backend/internal/payments/mock_remote_test.go backend/internal/payments/mock_remote_int_test.go backend/internal/payments/mockserver backend/internal/api backend/internal/commerce/app/app.go backend/internal/archtest/archtest.go docker-compose.yml e2e/scale/README.md .env.example` → `GO-API-149 feat(payments): durable mock gateway process with scripted refund and query outcomes`.

### Task 9: PurchaseSaga — definition and the `orders` paths

**Files:**
- Create: `backend/internal/orders/saga_purchase.go`, `saga_purchase_test.go`, `saga_int_test.go`.
- Modify: `backend/internal/orders/repo.go` (`Order.CreatedAt time.Time`, `Order.PaidAt *time.Time`; `orderCols` + `created_at, paid_at`), `create.go` (`insertOrder`: the order INSERT becomes `… ON CONFLICT (code) DO NOTHING RETURNING created_at` — `pgx.ErrNoRows` = code taken, as `RowsAffected() == 0` today — and the function's last statement is the `Advance`; its signature is unchanged; `Cancel` pending branch), `expire.go` (`OnHoldExpiring` after the successful `Transition`), `cancel_show.go` (`cancelPending`), the `Service` struct (field `Saga *saga.Engine`), `backend/internal/commerce/app/app.go` (build the engine once, set it on both orders services, `Register` the definition).

**Interfaces:**
- Consumes: `saga.Engine`, `saga.Definition`, `saga.Event`.
- Produces (package `orders`):
```go
const Vertical = "ticketing"
const ( StepHold saga.Step = "HOLD"; StepPaymentAttempt saga.Step = "PAYMENT_ATTEMPT"; StepFulfil saga.Step = "FULFIL"; StepNotify saga.Step = "NOTIFY" )
const ( TrigCreated saga.Trigger = "order_created"; TrigAttempt saga.Trigger = "attempt_inserted"; TrigReleased saga.Trigger = "released"
        TrigCaptured saga.Trigger = "captured"; TrigRefunded saga.Trigger = "order_refunded"
        TrigFulfilled saga.Trigger = "fulfilment.completed"; TrigFulfilFailed saga.Trigger = "fulfilment.failed"
        TrigEmailSent saga.Trigger = "email.sent"; TrigEmailFailed saga.Trigger = "email.failed"
        TrigRefundApproved saga.Trigger = "refund_approved"; TrigRefundRequested saga.Trigger = "refund_requested" ) // the last two belong to the refund definition; declared here because orders creates refunds too (Task 10)
func (s *Service) PurchaseSaga() saga.Definition          // Retry / Resolve set in Task 15, Replies in Task 12, After in Task 13
func PurchaseDomain(o Order, status Status, facts map[string]bool) saga.Domain   // Key o.ID, Vertical, Status string(status) — the status the caller has just written, NOT o.Status —, CreatedAt o.CreatedAt, PaidAt o.PaidAt: both as stored by the database (R11). insertOrder fills o.CreatedAt from RETURNING; markPaid sets o.PaidAt from readSnapshot before calling (Task 11)
func (s *Service) advance(ctx context.Context, tx pgx.Tx, o Order, status Status, trig saga.Trigger, reason string) error
```
- Transition table of `PurchaseSaga()` — complete (spec §10.3 + C3–C5 + R7); anything else is unexpected (silent for pre-cutoff orders):

| From | Trigger | To |
|---|---|---|
| missing | `order_created` | `RUNNING, HOLD` |
| `RUNNING, HOLD` | `attempt_inserted` | `RUNNING, PAYMENT_ATTEMPT` |
| `RUNNING, PAYMENT_ATTEMPT` | `attempt_inserted` | no-op |
| `RUNNING, HOLD` \| `RUNNING, PAYMENT_ATTEMPT` | `released` | `COMPENSATED` |
| `RUNNING, HOLD` \| `RUNNING, PAYMENT_ATTEMPT` \| `COMPENSATED, HOLD` \| `COMPENSATED, PAYMENT_ATTEMPT` | `captured` | `RUNNING, FULFIL`, pivot |
| `RUNNING, FULFIL` \| `STUCK, FULFIL` \| `WAITING_HUMAN, FULFIL` | `fulfilment.completed` | `COMPLETED`, done `FULFIL` |
| `RUNNING, FULFIL` | `deadline` | `STUCK, FULFIL` |
| `RUNNING, FULFIL` \| `STUCK, FULFIL` | `fulfilment.failed` | `WAITING_HUMAN, FULFIL` |
| `STUCK, FULFIL` \| `WAITING_HUMAN, FULFIL` | `staff_retry` | `RUNNING, FULFIL` |
| `STUCK, FULFIL` \| `WAITING_HUMAN, FULFIL` | `staff_resolve` | `COMPLETED`, done `FULFIL` |
| `RUNNING, FULFIL` \| `STUCK, FULFIL` \| `WAITING_HUMAN, FULFIL` | `order_refunded` (R7: the order became `REFUNDED`) | `COMPENSATED` (step stays `FULFIL`) |
| `COMPLETED, *` | `order_refunded` | no-op |
| `COMPLETED, *` \| `COMPENSATED, *` | `fulfilment.completed` \| `fulfilment.failed` | no-op (R7: a late reply never reopens) |
| `COMPLETED, *` \| `RUNNING, FULFIL` \| `STUCK, FULFIL` \| `WAITING_HUMAN, FULFIL` | `email.sent` | keep; done `NOTIFY`; `degraded = false` |
| same four | `email.failed` | keep; `degraded = true` |
| `COMPENSATED, *` | `email.sent` \| `email.failed` | no-op |
| `COMPLETED, *` | `deadline` | keep; `degraded = true` (the NOTIFY timer; Task 13's handler fires it only when `NOTIFY` is not `DONE`) |

  (`COMPENSATED, FULFIL` is not a source of `captured`: a refunded order never takes `markPaid` again — `Apply` sends it to the `DUPLICATE_PAYMENT` branch.)
- `Remote`: `FULFIL` + vertical `ticketing` → 5 min. `Implied(d, steps, cutoff)`: `PENDING_PAYMENT` → `RUNNING` at `PAYMENT_ATTEMPT` when `Facts["hasAttempt"]` else `HOLD`; `PAID` / `FULFILLED` / `PARTIALLY_REFUNDED` → `COMPLETED` (pivot) when the `FULFIL` step row is `DONE` **or `d.PaidAt != nil && d.PaidAt.Before(cutoff)`** (Cutoff matrix), else `RUNNING, FULFIL` with pivot (a paid status with `PaidAt == nil` cannot be stored — `TransitionBy` sets it — and is treated as paid at/after the cutoff); `REFUNDED` → `COMPLETED` (pivot) when `FULFIL` is `DONE` or paid before the cutoff, else `COMPENSATED, FULFIL` (pivot); `EXPIRED` / `CANCELLED` → `COMPENSATED` at `PAYMENT_ATTEMPT` when `hasAttempt` else `HOLD`. `Load`: `LockOrder` → `PurchaseDomain(o, o.Status, {hasAttempt: EXISTS payment_attempt, hasBuyerEmail: platform.NormalizeEmail(buyer_email) ok})`; `ErrNotFound` → `saga.ErrNoDomain`.
- Call sites (each the **last** statement of its transaction's domain work, after the outbox row): `insertOrder` → `order_created`; `Cancel` → `released`, reason `CUSTOMER_CANCEL`; `OnHoldExpiring` → `released`, `HOLD_EXPIRED`; `cancelPending` → `released`, `SALE_CANCELLED`.

- [ ] **Step 1: Failing tests.** Unit: `TestPurchaseDefinitionValid`; `TestPurchaseTable` — one sub-test per table row through `saga.AdvanceForTest`, asserting position, `PastPivot`, `Done`, `Degraded`, `FinishedAt` set / cleared; `TestPurchaseUnlisted` — `(COMPLETED, FULFIL) + released`, `(RUNNING, FULFIL) + order_created` → `Unexpected` (order after the cutoff), position from `Implied`; `TestPurchaseImplied` over every order status × {paid before / after the cutoff} × {`FULFIL` done / not}: in particular `PAID`, paid before the cutoff, no steps → `COMPLETED`, and `advance` with `Ensure` on a missing row then sets no `Start` and no `DeadlineAt`. `TestCutoffMatrix` — table-driven, one case per row of the Cutoff matrix's purchase table (created before/after × paid never/before/at-after × row missing/present), each driven through `saga.AdvanceForTest` with `PurchaseSaga()` for a listed trigger and an unlisted one: asserts `Changed`, `Insert`, the position, `Unexpected`, `LastError == nil` where the matrix says silent, and `Start` / `DeadlineAt` where it says "+ deadline". `TestCutoffBoundary` (int): `created_at` forced by SQL to exactly the cutoff → `Create`-equivalent `advance` writes a row; one microsecond earlier → no row after create, cancel and expiry, no log, counter unchanged. Int (engine with a past cutoff): `TestCreateHotPath` — after `Create`: exactly one `saga` row `(purchase, orderId, ticketing, RUNNING, HOLD)`, `id = saga.ID(…)`; in the create transaction, by tracer: one `INSERT INTO saga`, zero statements naming `saga_step`, zero `saga.deadline` job inserts, exactly one extra batch (round trip) compared with a nil-engine run. `TestCancelCompensates`, `TestExpiryCompensates`, `TestCancelShowPendingCompensates` — `COMPENSATED`, `finished_at` set, `dticket_saga_compensations_total{kind="purchase",reason=…}` +1 (`CUSTOMER_CANCEL`, `HOLD_EXPIRED`, `SALE_CANCELLED`); each adds ≤ 2 batches. `TestExpiryAfterPaidIsNoOp` — `SKIP_RELEASE`, saga row untouched. `TestDarkWithoutCutoff` — `Saga == nil`: create, cancel, expire run as today, `saga` empty. `TestFutureCutoffWritesNothing` — engine with a cutoff ahead: same (every order's stored `created_at` is before it). `TestCreateUsesStoredCreatedAt` — the domain's `CreatedAt` (captured by a test `After` hook on the definition) equals the `orders.created_at` the database stored, to the microsecond (a Go-side `time.Now()` would differ, so the test needs no injectable clock).
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/orders/ -run 'Purchase|CutoffMatrix' && go test -tags int ./internal/orders/ -run 'HotPath|Compensat|Dark|FutureCutoff|ExpiryAfterPaid|CutoffBoundary|StoredCreatedAt'`.
- [ ] **Step 3: Implement.** `app.go`: `engine := saga.New(saga.Options{Cutoff: cfg.SagaCutoff, Log: log})`; when non-nil, `engine.Register(orderSvc.PurchaseSaga())` with the request-pool service.
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./internal/orders/... ./internal/commerce/...`.
- [ ] **Step 5: Commit** — `git add backend/internal/orders backend/internal/commerce/app/app.go` → `GO-API-149 feat(orders): purchase saga definition; create, cancel, expiry and cancel-show advance it`.

### Task 10: RefundSaga — definition, creation and the refund paths

**Files:**
- Create: `backend/internal/payments/saga_refund.go`, `saga_refund_test.go`, `saga_refund_int_test.go`.
- Modify: `backend/internal/orders/saga_purchase.go` (`RefundCreated`), `backend/internal/orders/cancel_show.go` (`refundPaid`), `backend/internal/payments/apply.go` (`autoRefund`, `amountMismatch`; `Service.Saga *saga.Engine`), `refund.go` (`refundRow` gains `Budget int` from `refund.call_budget` and `CreatedAt time.Time` from `refund.created_at`; the `maxRefundCalls` check at line 233; `refundSucceeded`, `refundOrder`, `refundManual`, `refundStalled`; `refundJob`), `backend/internal/commerce/app/app.go` (register the definition), `backend/internal/outbox/addafterlock_test.go`.

**Interfaces:**
- Consumes: `saga.*`, `orders.Vertical`, `orders.PurchaseDomain`, `orders.TrigRefunded`, `orders.TrigRefundApproved`, `orders.TrigRefundRequested`.
- Produces:
```go
// package orders (saga_purchase.go) — used by orders.refundPaid and by payments
func RefundCreated(ctx context.Context, tx pgx.Tx, e *saga.Engine, o Order, refundID, status string, refundCreatedAt time.Time) error
//   Event{Kind: saga.KindRefund, Trigger: TrigRefundApproved (status APPROVED) | TrigRefundRequested (REQUESTED),
//         Domain: {Key: refundID, ParentKey: o.ID, Vertical, Status: status, CreatedAt: refundCreatedAt, PaidAt: o.PaidAt}}

// package payments
const ( StepApprove saga.Step = "APPROVE"; StepGatewayRefund saga.Step = "GATEWAY_REFUND"; StepApply saga.Step = "APPLY"; StepRevertFulfilment saga.Step = "REVERT_FULFILMENT" )
const ( TrigRefundRequested = orders.TrigRefundRequested; TrigRefundApproved = orders.TrigRefundApproved
        TrigRefundRejected saga.Trigger = "refund_rejected"; TrigRefundDone saga.Trigger = "refund_done"; TrigRefundApplied saga.Trigger = "refund_applied"
        TrigRefundManual saga.Trigger = "refund_manual"; TrigRefundStalled saga.Trigger = "refund_stalled"
        TrigReverted saga.Trigger = "fulfilment.reverted"; TrigRevertRefused saga.Trigger = "fulfilment.revert_refused" )
func (s *Service) RefundSaga() saga.Definition
func RefundDomain(refundID, status string, refundCreatedAt time.Time, o orders.Order, facts map[string]bool) saga.Domain   // ParentKey o.ID, CreatedAt refundCreatedAt (refund.created_at), PaidAt o.PaidAt
func insertRefund(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt, kind, status string, amount int64, reason string) (id string, createdAt time.Time, err error)   // RETURNING id::text, created_at; "" when it existed
type refundJob struct{ RefundID string "refundId"; Attempt int "attempt,omitempty" }   // dedupe "refund:<id>" (Attempt 0) or "refund:<id>:<attempt>"
func refundJobKey(id string, attempt int) string
```
- Transition table of `RefundSaga()` (complete):

| From | Trigger | To |
|---|---|---|
| missing | `refund_requested` | `WAITING_HUMAN, APPROVE` (C6) |
| missing | `refund_approved` | `RUNNING, GATEWAY_REFUND` |
| `WAITING_HUMAN, APPROVE` | `refund_approved` | `RUNNING, GATEWAY_REFUND`, done `APPROVE` |
| `WAITING_HUMAN, APPROVE` | `refund_rejected` | `COMPENSATED` |
| `RUNNING` \| `STUCK` \| `WAITING_HUMAN`, `GATEWAY_REFUND` | `refund_done` | `COMPLETED`, pivot, done `GATEWAY_REFUND` |
| same three | `refund_applied` | `RUNNING, REVERT_FULFILMENT`, pivot, done `GATEWAY_REFUND`, `APPLY` |
| `RUNNING` \| `STUCK`, `GATEWAY_REFUND` | `refund_manual` | `WAITING_HUMAN, GATEWAY_REFUND` |
| `RUNNING, GATEWAY_REFUND` | `refund_stalled` | `STUCK, GATEWAY_REFUND` |
| `STUCK, GATEWAY_REFUND` | `refund_stalled` | no-op |
| `STUCK` \| `WAITING_HUMAN`, `GATEWAY_REFUND` | `staff_retry` | `RUNNING, GATEWAY_REFUND` |
| `RUNNING` \| `STUCK` \| `WAITING_HUMAN`, `REVERT_FULFILMENT` | `fulfilment.reverted` | `COMPLETED`, done `REVERT_FULFILMENT` |
| `RUNNING` \| `STUCK`, `REVERT_FULFILMENT` | `fulfilment.revert_refused` | `WAITING_HUMAN, REVERT_FULFILMENT` |
| `RUNNING, REVERT_FULFILMENT` | `deadline` | `STUCK, REVERT_FULFILMENT` |
| `STUCK` \| `WAITING_HUMAN`, `REVERT_FULFILMENT` | `staff_retry` | `RUNNING, REVERT_FULFILMENT` |
| `STUCK` \| `WAITING_HUMAN`, `REVERT_FULFILMENT` | `staff_resolve` | `COMPLETED`, done `REVERT_FULFILMENT` |
| `COMPLETED, *` | `fulfilment.reverted` \| `fulfilment.revert_refused` | no-op |

  (`WAITING_HUMAN, GATEWAY_REFUND` as a source of `refund_done` / `refund_applied` is the staff-resolve path of Task 15; from `STUCK` they are reached only by the worker itself.)
- `Parent: saga.KindPurchase`. `Remote`: `REVERT_FULFILMENT` + `ticketing` → 5 min. `Implied`: `REQUESTED` → `WAITING_HUMAN, APPROVE`; `APPROVED` / `PROCESSING` / `FAILED` → `STUCK, GATEWAY_REFUND` when `Facts["stalled"]`, else `RUNNING, GATEWAY_REFUND`; `MANUAL_REQUIRED` → `WAITING_HUMAN, GATEWAY_REFUND`; `REJECTED` → `COMPENSATED`; `SUCCEEDED` → `RUNNING, REVERT_FULFILMENT` (pivot) when `Facts["appliesToOrder"]`, that step row is not `DONE` and `saga.InScope(d, cutoff)`, else `COMPLETED` (pivot). `Load`: read `refund.order_id` (no lock), `orders.LockOrder`, read the refund row; `appliesToOrder` = an `order_status_history` row of the order with `metadata->>'refundId' = <id>`; `stalled` = an `OPEN` `REFUND_STALLED` incident names the refund.
- Wiring:
  - `autoRefund` and `orders.refundPaid` (after their `refund.approved`) → `orders.RefundCreated(…, "APPROVED", createdAt)`; `amountMismatch`, when `insertRefund` returned an id → `RefundCreated(…, "REQUESTED", createdAt)`. `createdAt` is the `created_at` the refund INSERT returned (`refundPaid`'s own INSERT gains `RETURNING id::text, created_at`).
  - `handleRefund`: `if r.Calls >= r.Budget` replaces `>= maxRefundCalls` (`call_budget` defaults to `maxRefundCalls`).
  - `refundOrder`: its outbox row becomes `outbox.AddWith(…, {dt-vertical, dt-idempotency-key: saga.StepKey(saga.ID(saga.KindRefund, r.ID), StepRevertFulfilment, saga.Execute)})` when `s.Saga.Enabled()` — **always then, also when the refund is out of scope and has no saga row** (the id is deterministic, so no read is needed; one rule for the writer; the reply consumer applies the Cutoff matrix to a key whose row does not exist, Task 12 step 5).
  - `refundSucceeded`, after `refund.completed`, in lock order refund → saga: when `refundOrder` changed the order (`to != ""`) → child `refund_applied`; **and when `to == orders.StatusRefunded`** → parent `orders.TrigRefunded` with `PurchaseDomain(o, to, …)`, reason `REFUNDED_BEFORE_FULFILMENT` (R7; a no-op on a `COMPLETED` purchase). Otherwise child `refund_done`.
  - `refundManual`, after `refund.failed` → `refund_manual` (`Reason` = the failure reason).
  - `refundStalled`: the `NOT EXISTS` sub-select gains `AND i.status = 'OPEN'` (C7); the `jobDone` sub-select matches the dedupe key of the running job (`refundJobKey(id, attempt)`, passed in); when the insert affected a row, one transaction `orders.LockOrder` → `Advance(refund_stalled)`; its error is logged, never returned.

- [ ] **Step 1: Failing tests.** Unit: `TestRefundDefinitionValid`; `TestRefundTable` (one sub-test per row); `TestRefundImplied` (incl. `stalled`, and `SUCCEEDED` of an out-of-scope refund → `COMPLETED`); `TestRefundCutoffMatrix` — the refund paragraph of the Cutoff matrix as a table through `saga.AdvanceForTest`: refund created at the cutoff on an order from before it → child inserted, not silent; refund created before, order never paid after, no row → `Changed = false`; same with a row → silent. Int (engine with a past cutoff; gateway = `payments.Mock` with `Script`): `TestAutoRefundStartsChild` — duplicate payment: PurchaseSaga unchanged, child `RUNNING, GATEWAY_REFUND`, `parent_id = saga.ID(purchase, orderId)`. `TestDuplicateRefundCompletesAtR2` — child `COMPLETED`, `past_pivot`, step `GATEWAY_REFUND` `DONE`, no `APPLY` / `REVERT_FULFILMENT` rows, order still `PAID`, no `order.refunded`, `refund.completed` written. `TestSaleCancelledRefundAppliesAndAwaitsRevert` — purchase saga already `COMPLETED`; cancel-show then `HandleRefund`: order `REFUNDED`, child `RUNNING, REVERT_FULFILMENT`, `deadline_at ≈ now + 5 min`, job `saga:<id>:REVERT_FULFILMENT:0`, `order.refunded` with `headers->>'dt-idempotency-key' = '<childId>:REVERT_FULFILMENT:execute'`; purchase saga still `COMPLETED`. `TestFullRefundBeforeFulfilmentCompensatesPurchase` — purchase saga `RUNNING, FULFIL` (tickets not issued): same flow → purchase `COMPENSATED`, step `FULFIL`, `deadline_at IS NULL`, `finished_at` set, compensations counter `reason="REFUNDED_BEFORE_FULFILMENT"` +1; the pending `saga:<id>:FULFIL:0` job later runs as a no-op (asserted in Task 13's `TestStaleDeadlineIsNoOp` shape: row untouched). `TestPartialRefundLeavesPurchaseAtFulfil` — `refundOrder` yields `PARTIALLY_REFUNDED` (fixture: order with `refunded_amount` short of total after the refund): purchase stays `RUNNING, FULFIL`. `TestSaleCancelledOfCancelledOrderCompletesAtR2`. `TestFiveAnsweredRefusalsWaitForHuman` — `Script(ref, refund: "refuse"×5)`: child `WAITING_HUMAN, GATEWAY_REFUND`, `last_error` not empty, mock refund calls 5. `TestPermanentRefusalWaitsForHuman`. `TestSevenGatewayErrorsStick` — `Script(ref, refund: ["error"], query: "error"×6)`, the job's `run_at` advanced by the test between runs: `refund.gateway_errors = 7`, `attempt_count = 1`, incident `REFUND_STALLED`, child `STUCK`; then (scripts exhausted: query answers `NOT_FOUND`, refund `ok`) → `COMPLETED`. `TestStalledAgainAfterIncidentResolved` — the incident set `RESOLVED` by SQL, `gateway_errors` reset, seven more failures → a second incident, child `STUCK` again. `TestAmountMismatchChildWaitsForApproval` — received > 0: child `WAITING_HUMAN, APPROVE`, no job; received 0: no child. `TestCallBudgetFromRow` — refund at `attempt_count = 5`, `call_budget = 10`, status `FAILED`: the handler queries first, then calls once more; with `call_budget = 5` → `MANUAL_REQUIRED`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/payments/ -run 'RefundDefinition|RefundTable|RefundImplied|RefundCutoffMatrix' && go test -tags int ./internal/payments/ -run 'Child|AtR2|AwaitsRevert|BeforeFulfilment|Partial|WaitForHuman|Stick|StalledAgain|Mismatch|CallBudget'`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./internal/payments/... ./internal/orders/...`.
- [ ] **Step 5: Commit** — `git add backend/internal/payments backend/internal/orders backend/internal/commerce/app/app.go backend/internal/outbox/addafterlock_test.go` → `GO-API-149 feat(payments): refund saga; every refund-creating branch and the refund worker advance it`.

### Task 11: PurchaseSaga — attempt insert and every `Apply` branch

**Files:**
- Modify: `backend/internal/payments/attempt.go` (`prepareAttempt`, after the `INSERT INTO payment_attempt` at line 259 and its `payment.query` job), `apply.go` (`markPaid`, `failed`, `saleCancelled`, `late`).
- Test: `backend/internal/payments/saga_apply_int_test.go`.

**Interfaces:** Consumes `orders.PurchaseDomain(o, status, facts)`, `orders.Trig*`, `orders.RefundCreated`, `saga.StepKey`, `saga.ID`. Produces nothing new. Every call passes the status **just written** (`o` from `LockOrder` holds the old one).

| Code path | Saga effect |
|---|---|
| `prepareAttempt`, a **new** attempt row inserted (not the reuse paths) | `attempt_inserted`, status `PENDING_PAYMENT`, `hasAttempt` |
| `markPaid(late = false / true)` | after `readSnapshot`, `o.PaidAt = snap.PaidAt` (the `paid_at` the database stored in this transaction — R11); `order.paid` written with `outbox.AddWith` headers `{dt-vertical, dt-idempotency-key: saga.StepKey(saga.ID(saga.KindPurchase, o.ID), orders.StepFulfil, saga.Execute)}` when the engine is enabled; then, last, `captured` with status `PAID`, `hasAttempt`, `hasBuyerEmail` |
| `failed`, the 5th consecutive failure (order → `CANCELLED`) | `released`, status `CANCELLED`, reason `PAYMENT_FAILED_REPEATEDLY` |
| `failed`, fewer failures / attempt already final | nothing |
| `saleCancelled` | release hold → transition → `order.cancelled` → `autoRefund` (child) → **last** `released`, status `CANCELLED`, reason `SALE_CANCELLED` |
| `late`, re-acquired | through `markPaid(late = true)` — the reopen |
| `late`, refund branch (no stock, show started, sale closed, admission used, or the `late_revive` rollback) | PurchaseSaga untouched; child through `autoRefund` |
| order `CANCELLED` → `LATE_PAYMENT`; order already paid → `DUPLICATE_PAYMENT` | PurchaseSaga untouched; child through `autoRefund` |
| `amountMismatch` | PurchaseSaga untouched; child only when the refund row was inserted |
| `Duplicate`, `Pending` outcomes | nothing |

Saga rows of one order are only ever locked under that order's lock, so parent-then-child (child creation) and child-then-parent (`saleCancelled`, R7) cannot deadlock each other. The `orders_one_live_per_admission` 23505 fires inside `TransitionBy`, before the outbox row and before `Advance`, so the reopen is never half-written.

- [ ] **Step 1: Failing tests** (`saga_apply_int_test.go`, tag `int`, fixtures of `apply_int_test.go`; engine cutoff in the past unless stated). `TestAttemptMovesToPaymentAttempt` — first attempt: `RUNNING, PAYMENT_ATTEMPT`; second attempt: row unchanged, no ERROR log. `TestCaptureArmsFulfil` — `RUNNING, FULFIL`, `past_pivot`, `deadline_at ≈ now + 5 min`, one `saga_step (FULFIL, execute, STARTED)` with `step_key = "<id>:FULFIL:execute"`, one job `saga:<id>:FULFIL:0`, `order.paid` with that key and `dt-vertical = ticketing` in `headers`. `TestApplyStormOneCapture` — 5 IPN + 3 query + 1 return concurrently: one `PAID`, one `FULFIL` step row, one deadline job, `unexpected_total` unchanged. `TestFifthFailureCompensates`. `TestSaleCancelledCompensatesWithChild`. `TestLateCaptureReopensSaga` — expire, then success with stock: order `PAID` reason `LATE_PAYMENT_REHELD`, saga `RUNNING, FULFIL`, `finished_at IS NULL`, `past_pivot`. `TestLateWithoutStockKeepsCompensated`. `TestLateReviveConflictKeepsCompensated` — built on the race of `TestApplyLateRacesANewOrderOfTheAdmission` (`apply_int_test.go:240`): saga `COMPENSATED`, no `FULFIL` step row, no deadline job, child present. `TestExpiryRacesIPN` — both commit orders, forced by holding the order lock in the test: expiry first → reopen (stock free) or refund (stock taken); IPN first → expiry is `SKIP_RELEASE`, saga stays `RUNNING, FULFIL`. `TestDuplicatePaymentLeavesPurchaseSaga`. `TestApplyCommitsOnUnexpectedSaga` — the saga row set to `(COMPLETED, FULFIL)` by SQL before a first capture: `Apply` returns `Applied`, order `PAID`, `order.paid` written, counter `{from="COMPLETED/FULFIL",trigger="captured"}` +1, ERROR log `alert=P1`, row now `RUNNING, FULFIL` (implied from status `PAID`, **not** the stale `PENDING_PAYMENT`) with `last_error` set. `TestApplyOnPreCutoffOrderIsSilent` (Cutoff matrix row "before / at-after") — order created before the cutoff, captured after it: (a) no saga row, (b) a stale `RUNNING, HOLD` row with an unlisted situation forced (`COMPLETED, FULFIL` by SQL): `Apply` success → row `RUNNING, FULFIL` with a deadline, `last_error IS NULL`, counter unchanged. `TestApplyHotPathBudget` — by tracer: the attempt transaction adds ≤ 2 batches, one `UPDATE saga`, zero statements on `saga_step` / `saga.deadline`; the capture transaction adds ≤ 2 batches containing one `UPDATE saga`, one `saga_step` upsert, one `saga.deadline` job insert.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/payments/ -run 'PaymentAttempt|ArmsFulfil|OneCapture|Compensat|Reopens|RacesIPN|LeavesPurchase|Unexpected|PreCutoff|HotPath'`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./internal/payments/... ./internal/orders/... ./internal/outbox/`.
- [ ] **Step 5: Commit** — `git add backend/internal/payments` → `GO-API-149 feat(payments): attempt insert and every Apply branch advance the purchase saga; order.paid carries the step key`.

### Task 12: Reply consumer `commerce.saga-replies`

**Files:**
- Create: `backend/internal/saga/replies.go`, `backend/internal/saga/replies_int_test.go`.
- Modify: `backend/internal/orders/saga_purchase.go` and `backend/internal/payments/saga_refund.go` (fill `Replies`), `backend/internal/commerce/app/app.go` (start the consumer on `wpool` only when the engine is enabled), `docs/system/architecture.md` (group table).

**Interfaces:**
- Produces: `const ReplyGroup = "commerce.saga-replies"`; `func (e *Engine) ReplyConfig(pool *pgxpool.Pool, brokers []string) kafkax.ConsumerConfig` — `Group: ReplyGroup`, `Topics: {"dticket.commerce.fulfilment.v1", "dticket.notification.email.v1"}`, `DLQ: true`, no `StartLookback` (the group reads the backlog; R8 makes that harmless); `func (e *Engine) HandleReply(pool *pgxpool.Pool) func(context.Context, kafkax.Record) error`.
- `Replies`: purchase `{"fulfilment.completed": {StepFulfil, saga.StepDone, TrigFulfilled}, "fulfilment.failed": {StepFulfil, saga.StepFailed, TrigFulfilFailed}, "email.sent": {StepNotify, saga.StepDone, TrigEmailSent}, "email.failed": {StepNotify, saga.StepFailed, TrigEmailFailed}}`; refund `{"fulfilment.reverted": {StepRevertFulfilment, saga.StepDone, TrigReverted}, "fulfilment.revert_refused": {StepRevertFulfilment, saga.StepFailed, TrigRevertRefused}}`.
- Handler, one transaction per record:
  1. a type no definition lists → nil;
  2. `r.Key` not a UUID, or an undecodable payload (`protojson`, `DiscardUnknown`) → `kafkax.ErrPermanent`;
  3. `kafkax.Inbox(ctx, tx, ReplyGroup, r.EventID())`, not fresh → nil;
  4. the root order: `purchase.Load(ctx, tx, r.Key)` (takes the order lock) — `ErrNoDomain` → `ErrPermanent` (DLQ: no such order);
  5. the saga key: for a definition without a parent, `r.Key`. With a parent: the saga id parsed from `dt-idempotency-key` → when that row **exists**, its `key` (its `parent_id` must be `ID(parent, r.Key)`, else `ErrPermanent`: a key of another order's saga); when that row **does not exist**, the reply is treated as headerless (commerce writes the key for refunds that have no row yet, Task 10) and step 6 decides; without the header, the open child of `ID(parent, r.Key)` at the reply's step (`ORDER BY created_at DESC LIMIT 1`); none → resolved by step 6 (a) / (b) when they apply, else `ErrPermanent`;
  6. **Cutoff matrix, column "Reply consumer":** the target saga row does not exist and — (a) the order was created before the cutoff and `paid_at IS NULL OR paid_at < cutoff` → return nil (the inbox row commits; nothing else is written; no log above DEBUG); (b) the order was created at/after the cutoff and `paid_at IS NULL` (R15) → return a plain (retryable, not `ErrPermanent`) error `saga: reply <type> for order <id> that has no saga and was never paid`: the transaction rolls back, and after `kafkax.MaxTries` the record is on the DLQ topic (P1). Otherwise continue: `Advance` creates a missing row itself (silently when the domain row is from before the cutoff, as unexpected otherwise);
  7. `dom`: the purchase domain of step 4, or `def.Load(ctx, tx, key)` for a refund (re-locks the same order);
  8. `e.Advance(ctx, tx, Event{Kind, Trigger, Domain: dom, Reply: &StepWrite{Step, Status}, ReplyEventID: r.EventID(), Reason: payload reason})` — the step row is written by `Advance`, after the saga row exists, whether or not the saga has reached that step.

- [ ] **Step 1: Failing tests** (tag `int`, `StartPG` + `StartKafka`; a fixture pair of definitions local to the `saga` package, so it imports neither `orders` nor `payments`). `TestReplyCompletes` — terminal, step row `DONE` with `reply_event_id`, `dticket_saga_step_seconds` observed once. `TestReplyDuplicateEvent` — one inbox row, no second write. `TestReplyRepeatedWithNewEventID` — `updated_at` equal. `TestReplyBeforeStepReached` — step row `DONE`, saga position unchanged; then the pivot trigger → terminal in that call. `TestReplyFailedThenCompleted` → `WAITING_HUMAN` (with the ERROR log `alert=P1` "remote step refused") then terminal. `TestLateCompletedDoesNotReopen` — parent at `COMPENSATED` after its pivot (R7 shape): reply `DONE` → state stays `COMPENSATED`, `finished_at` unchanged, no deadline job. `TestReplyUnknownOrderGoesToDLQ` — the record is on `dticket.dlq.commerce.saga-replies.v1` with `dt-dlq-error`. `TestReplyForeignStepKeyGoesToDLQ` — the header names an **existing** refund saga whose parent is another order. `TestReplyWithoutHeaderFindsChild`. `TestReplyCutoffMatrix` — table-driven over the "Reply consumer" column of the Cutoff matrix, every row with a missing saga row, replies `fulfilment.completed`, `email.sent`, `fulfilment.reverted` (with and without a header): created before the cutoff and paid never / before it → handler returns nil, `saga` and `saga_step` stay empty, nothing on the DLQ topic, no ERROR log; refund created before the cutoff on an order created and paid before it, `fulfilment.reverted` **with** the header `<ID(refund, id)>:REVERT_FULFILMENT:execute`, no saga row → nil, nothing written, nothing on the DLQ (the N7 case); created at/after the cutoff, never paid (R15) → the handler returns a non-permanent error every time, no inbox row, `saga` empty, and through the consumer the record is on `dticket.dlq.commerce.saga-replies.v1` after 5 tries; created before, paid exactly at the cutoff → row created with `last_error IS NULL`, counter unchanged, reply applied; created and paid after → row created by `Advance` (P1, counter), reply applied. `TestReplyLocksOrderBeforeSaga` — a transaction holding the order lock blocks the handler; no deadlock with a transaction holding order then saga. In `orders` / `payments` (unit): `TestRepliesNameKnownSteps`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/saga/ -run 'Reply|LateCompleted' && go test ./internal/orders/ ./internal/payments/ -run RepliesName`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./internal/saga/ ./internal/commerce/...`.
- [ ] **Step 5: Commit** — `git add backend/internal/saga backend/internal/orders/saga_purchase.go backend/internal/payments/saga_refund.go backend/internal/commerce/app/app.go docs/system/architecture.md` → `GO-API-149 feat(saga): reply consumer commerce.saga-replies with inbox dedupe and DLQ`.

### Task 13: Deadlines, sweep and gauges

**Files:**
- Create: `backend/internal/saga/deadline.go`, `backend/internal/saga/gauges.go`, `backend/internal/saga/deadline_int_test.go`.
- Modify: `backend/internal/orders/saga_purchase.go` (`After`: the NOTIFY timer), `backend/internal/commerce/app/app.go`, `docs/system/operations.md` (jobs table, metrics table).

**Interfaces:**
- Produces: `func (e *Engine) RegisterJobs(r *jobs.Runner, pool *pgxpool.Pool)` — `r.Handle(QueueDeadline, …, 30*time.Second, 8)` and `r.Every("saga.sweep", time.Minute, …)`; `func (e *Engine) RunGauges(ctx context.Context, pool *pgxpool.Pool, every time.Duration)` (app passes 15 s; a goroutine per process, not `Every`: each replica exports its own gauges, so alert rules aggregate with `max()`); `func (e *Engine) ArmTimer(ctx context.Context, tx pgx.Tx, r Row, s Step, at time.Time) error` (enqueue only: dedupe `DeadlineDedupe(r.ID, s, r.Attempts)`).
- Job payload `{sagaId, step, attempts}`. Handler: read the row without a lock (missing → done); `def.Load(ctx, tx, row.Key)` (order lock; `ErrNoDomain` → done with an ERROR log); lock the saga row `FOR NO KEY UPDATE`; **no-op** unless `row.Attempts == payload.attempts` and the timer still applies — remote step: `row.State == Running && row.Step == payload.step`; `NOTIFY`: `row.State == Completed`, the `NOTIFY` step row is not `DONE`, `degraded` is false. `deadline_at` in the future (remote steps) → `jobs.ErrRetryAt{At: deadline_at}`. Else `Advance(TrigDeadline)` with `Reason = "deadline passed: <step>"`.
- NOTIFY: `orders.PurchaseSaga().After` — when `after.State == Completed`, `before` was not `Completed`, and `ev.Domain.Facts["hasBuyerEmail"]` → `e.ArmTimer(ctx, tx, after, StepNotify, now + 30*time.Minute)`. (The `After` call itself is Task 5's.)
- Sweep: `SELECT id, step, attempts FROM saga WHERE finished_at IS NULL AND state = 'RUNNING' AND deadline_at < now() - interval '30 seconds' ORDER BY deadline_at LIMIT 200` → run the handler body for each (not a re-enqueue: a done job row with the same dedupe key would swallow it).
- Gauges (one grouped query over open rows + one over `STUCK`/`WAITING_HUMAN`): `dticket_saga_open{kind,step,state,vertical}`, `dticket_saga_stuck{kind,step}` (state `STUCK` and `past_pivot`), `dticket_saga_waiting_human_oldest_seconds` (now − oldest `updated_at` of `WAITING_HUMAN`; 0 when none). Series of a group that disappeared are reset to 0.

- [ ] **Step 1: Failing tests** (tag `int`). `TestDeadlineSticks` — `STUCK`, `last_error = "deadline passed: …"`; a later reply → terminal. `TestDeadlineNotDueRetriesAt`. `TestStaleDeadlineIsNoOp` — payload `attempts: 0`, row `attempts: 1`; payload for a step the saga has left; payload for a saga now `COMPENSATED` at the same step (R7) → row untouched in all three. `TestRearmedDeadlineNotSwallowed` — arm, let the job finish, `TrigRetry` → a second job row with dedupe `saga:<id>:<step>:1` and `done_at IS NULL`. `TestTimerFencedByClaimToken` — a handler outliving its lease whose job was re-claimed: its finish write affects 0 rows, the saga advanced exactly once. `TestSweepHandlesLostJob`. `TestNotifyTimerFlagsOnly` — `COMPLETED` saga, timer fires with no `NOTIFY` step → `degraded = true`, state unchanged, no ERROR log; with `NOTIFY` `DONE` → untouched. `TestNoNotifyTimerWithoutValidEmail` — empty and syntactically invalid buyer e-mail: no `saga:<id>:NOTIFY:*` job. `TestGauges` — expected values after one tick; an emptied group → 0.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/saga/ ./internal/orders/ -run 'Deadline|Timer|Sweep|Gauges|Notify'`.
- [ ] **Step 3: Implement**; `app.go`: when enabled, `engine.RegisterJobs(runner, wpool)` and `go engine.RunGauges(ctx, wpool, 15*time.Second)`.
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./internal/saga/ ./internal/jobs/`.
- [ ] **Step 5: Commit** — `git add backend/internal/saga backend/internal/orders/saga_purchase.go backend/internal/commerce/app/app.go docs/system/operations.md` → `GO-API-149 feat(saga): deadline job keyed by attempt, sweep, open/stuck/waiting gauges`.

### Task 14: Backfills and the invariants that replace I5

Introduction steps 4 and 5 (§10.4).

**Files:**
- Create: `backend/internal/commerce/app/backfill_sagas.go` (+ `backfill_sagas_int_test.go`), `backend/internal/payments/saga_invariants.go` (+ int test), `backend/internal/tickets/backfill_fulfilment.go` (+ int test), `backend/internal/saga/note.go`.
- Modify: `backend/internal/commerce/app/app.go` (`Main`: flag `-backfill-sagas`), `backend/cmd/ticketing/main.go` (flags `-backfill-fulfilment`, `-since`), `backend/internal/payments/reconcile.go` (`checkAll`), `docs/system/flows.md` (§0 lock order gains `→ saga`; the I5 paragraph at line 228), `docs/system/decisions.md` (line 40), `docs/system/operations.md` (invariants).

**Interfaces:**
- `saga.NoteStep(ctx context.Context, tx pgx.Tx, sagaID string, s Step, actor, note string) error` — inserts `(saga_id, s, execute, DONE, step_key, actor, note, finished_at now())`, `ON CONFLICT DO NOTHING`.
- `app.BackfillSagas(ctx context.Context, pool *pgxpool.Pool, e *saga.Engine, log *slog.Logger) (BackfillReport, error)`; `BackfillReport{Purchases, Refunds int}`. `commerce -backfill-sagas` builds the engine with both definitions, runs it on `COMMERCE_DATABASE_URL`, exits 0; exits 2 when `SAGA_CUTOFF` is empty or `SELECT now() < $cutoff` on the commerce database (the database clock, R11). **It only ever creates rows for domain rows that have none (R10): a candidate that has a saga row is skipped before any lock is taken, and re-checked under the order lock.** Candidates are read by keyset (1 000 ids per page, no transaction held across a page); **each candidate is its own small transaction**: `def.Load(ctx, tx, key)` (order lock, then the domain row) → `e.Advance(ctx, tx, Event{Kind, Trigger: saga.TrigReconcile, Domain: dom, Actor: "backfill"})`. `TrigReconcile` is listed by no transition, so the row is created at / moved to `Implied` — silently (rule 2) — and a remote step entered that way gets its step row and deadline job. Re-runnable. What each candidate becomes is the last column of the Cutoff matrix.
  1. Orders in `PENDING_PAYMENT`, `PAID`, `FULFILLED`, `PARTIALLY_REFUNDED`, `REFUNDED` **without** a purchase saga row → reconcile. Results (from `Implied`): paid before the cutoff → `COMPLETED`, then `saga.NoteStep(…, StepFulfil, "backfill", "pre-saga")` in the same transaction (C13); paid at/after the cutoff → `RUNNING, FULFIL` with its deadline (the ticketing backfill then completes it; one that stays open becomes `STUCK`, rightly); pending → `RUNNING` at `HOLD` / `PAYMENT_ATTEMPT`. `EXPIRED` / `CANCELLED` orders without a row: no row.
  2. Refunds in `REQUESTED`, `APPROVED`, `PROCESSING`, `FAILED`, `MANUAL_REQUIRED` without a refund saga row → reconcile (the engine ensures the parent first).
- `payments.CheckSagaInvariants(ctx context.Context, q Querier, cutoff time.Time) ([]inventory.Violation, error)`. **Scope per the Cutoff matrix (R12):**
  - `S1 paid after the cutoff, PAID > 10 min and not past FULFIL` — `orders.status = 'PAID' AND paid_at >= $cutoff AND paid_at < now() - interval '10 minutes'`, purchase saga missing or `state <> 'COMPLETED'`.
  - `S2 open order or refund without an open saga` — `PENDING_PAYMENT` orders with `created_at >= $cutoff`, and refunds in `REQUESTED` / `APPROVED` / `PROCESSING` / `FAILED` / `MANUAL_REQUIRED` with `refund.created_at >= $cutoff`, with no saga row whose `finished_at IS NULL`.
  - `S3 open saga without an open order or refund` — only sagas whose order has `created_at >= $cutoff OR paid_at >= $cutoff` (a refund saga is considered when that holds for its order **OR** `refund.created_at >= $cutoff`): purchase sagas `RUNNING` and not `past_pivot` whose order is not `PENDING_PAYMENT`; refund sagas with `finished_at IS NULL` at `APPROVE` / `GATEWAY_REFUND` whose refund is `SUCCEEDED` / `REJECTED`.
  `checkAll` runs them in its `REPEATABLE READ` snapshot when the engine is enabled (before the cutoff nothing is in scope, so they return nothing); violations are logged `alert=P1` and counted in `dticket_reconcile_violations_total{check}`. They are also the backstop for rows the C16 swallow path could not repair.
- `tickets.BackfillFulfilment(ctx context.Context, pool *pgxpool.Pool, since time.Time, log *slog.Logger) (int, error)` — for every order with `order_state.status IN ('PAID','FULFILLED')` that has at least one ticket and `min(ticket.issued_at) >= since`: one transaction per order, `lockOrderState`, emit `fulfilment.completed` (no step key) with its item ids. `ticketing -backfill-fulfilment -since <RFC 3339>`; `-since` missing → exit 2.

- [ ] **Step 1: Failing tests** (tag `int`). `TestBackfillSagasByStatus` — one order of every status on both sides of the cutoff and one refund of every status: every row's `(state, step, past_pivot, finished_at IS NULL)` as specified; pre-cutoff paid orders have the `pre-saga` step row and **no** `saga.deadline` job; a second run changes no `updated_at`; the expected state per case is read from the last column of the Cutoff matrix (the test table names the matrix row). `TestBackfillLeavesLiveRowsUntouched` (R10) — before the backfill, saga rows exist in every non-terminal position, on orders from both sides of the cutoff: purchase `RUNNING, HOLD`, `RUNNING, PAYMENT_ATTEMPT`, `RUNNING, FULFIL`, `STUCK, FULFIL`, `WAITING_HUMAN, FULFIL` (with `last_error`); refund `WAITING_HUMAN, APPROVE`, `RUNNING` / `STUCK` / `WAITING_HUMAN, GATEWAY_REFUND`, `RUNNING` / `STUCK` / `WAITING_HUMAN, REVERT_FULFILMENT` (refund `SUCCEEDED`); some deliberately not at their implied position. After the backfill `SELECT md5(string_agg(t::text, '' ORDER BY id)) FROM saga t WHERE id = ANY($1)` and the same over their `saga_step` rows and `saga.deadline` jobs are byte-identical to before. `TestBackfillLeavesNoPreCutoffStuck` — after the backfill, every `saga.deadline` job forced due, runner + sweep run once: no saga of an order created before the cutoff is `STUCK` or `WAITING_HUMAN` except those implied by a `MANUAL_REQUIRED` / `REQUESTED` / stalled refund, and none has `last_error`. `TestRepliesBeforeBackfillThenSweep` (R8; commerce + the reply handler called directly) — 20 pre-cutoff paid, issued orders; their `fulfilment.completed` and `email.sent` (and one `fulfilment.reverted`) handled **before** the backfill → every call returns nil, `saga` empty; then `BackfillSagas`; then deadlines forced due + sweep → all 20 `COMPLETED`, none `STUCK`, zero handler errors (nothing for the DLQ), `unexpected_total` unchanged. `TestBackfillDoesNotBlockHotPath` — while the backfill runs over 5 000 orders, a concurrent `Apply` under `lock_timeout 2s` on one of them succeeds (per-order transactions). `TestBackfillRefusesWithoutCutoff` — exit code 2 (empty, and later than the database's `now()`). `TestSagaInvariants` — clean database after a full purchase and a full refund → no violation; then by SQL, one case per row of the Cutoff matrix's "S1–S3" column: order created before but **paid at the cutoff**, 11 min ago, saga `RUNNING, FULFIL` → S1, and the same with no saga row → S1; created after, pending, no row → S2; refund created at the cutoff, `APPROVED`, no row → S2; created-after `RUNNING, HOLD` saga whose order is `EXPIRED` → S3; the same shapes on orders created and paid before the cutoff (and a refund created before it) → nothing. `TestBackfillFulfilmentSince` — three issued orders, one before `since`: two rows; an order without tickets: none. `TestBackfillThenReplyCompletes` — post-cutoff paid orders without a row: backfill → `RUNNING, FULFIL`; the ticketing backfill's events handled → `COMPLETED`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/commerce/app/ ./internal/payments/ ./internal/tickets/ -run 'Backfill|SagaInvariants|RepliesBeforeBackfill'`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && pnpm test:invariants` (still 10 blocks).
- [ ] **Step 5: Commit** — `git add backend/internal/commerce/app backend/internal/saga/note.go backend/internal/payments/saga_invariants.go backend/internal/payments/saga_invariants_int_test.go backend/internal/payments/reconcile.go backend/internal/tickets/backfill_fulfilment.go backend/internal/tickets/backfill_fulfilment_int_test.go backend/cmd/ticketing docs/system/flows.md docs/system/decisions.md docs/system/operations.md` → `GO-API-149 feat(saga): backfill commands and hourly saga invariants replacing I5`.

### Task 15: Staff operations — hooks, refund approval, routes

**Files:**
- Create: `backend/internal/commerce/commercehttp/sagas.go` (+ `sagas_int_test.go`), `backend/internal/saga/admin.go`, `backend/internal/payments/refund_admin.go` (+ int test).
- Modify: `backend/internal/commerce/commercehttp/commercehttp.go` (`Mount`, `WithSagas`), `backend/internal/orders/saga_purchase.go` and `backend/internal/payments/saga_refund.go` (`Retry`, `Resolve`), `backend/internal/payments/refund.go` (`refundSucceeded` gains `manual bool`), `backend/internal/commerce/app/app.go`, `backend/internal/outbox/addafterlock_test.go` (`golden` gains `orders/saga_purchase.go:<purchase Retry hook> fulfilment.requested`, `payments/saga_refund.go:<refund Retry hook> fulfilment.revert_requested`, `payments/refund_admin.go:ApproveRefund refund.approved` — each after `orders.LockOrder` in its transaction; use the real function names); and — so that `pnpm test:gateway` stays green with the new routes mounted — the two `location` blocks in `infra/compose/nginx.conf` and `infra/local/nginx.conf` (backoffice listeners: `/v1/admin/sagas`, `/v1/admin/refunds` → the commerce upstream, written like the `/v1/admin/risk-flags` block beside them) and the matching rows of `tools/gateway/routes.test.mjs` (tables at lines ~357, ~396, ~443). (See "Review 1: findings not applied", I-15.)

**Interfaces:**
- `saga` package: `ListFilter{States []State; Kind Kind; Vertical, Cursor string; Limit int}`; `List(ctx, q Querier, f ListFilter) ([]Row, string, error)` (order `updated_at DESC, id`; cursor = base64 of `(updated_at, id)`); `OrderKey(ctx, q Querier, r Row) (string, error)` (`r.Key` for a root, the parent's `key` otherwise); `var ErrNotActionable = errors.New("saga: not actionable")`; `(*Engine).Retry(ctx context.Context, q Querier, id, actor string) error`, `(*Engine).Resolve(ctx, q, id, actor, note string) error` — load the row (`ErrNotFound`), require state `STUCK` or `WAITING_HUMAN` and a hook (`ErrNotActionable` otherwise), call the hook; a hook may itself return `ErrNotActionable` wrapped with a message for staff.
- Hooks (each one transaction: `LockOrder` → domain work → `Advance` with `Actor`, `Note`; `TrigRetry` increments `attempts` at every step, rule 4):
  - purchase `Retry` at `FULFIL`: `outbox.AddWith(ctx, tx, "order", orderID, "fulfilment.requested", {orderId, lineIds: [], attempt: row.Attempts + 1}, {dt-vertical, dt-idempotency-key: StepKey(id, StepFulfil, Execute)})`, then `TrigRetry`. Never `order.paid`.
  - purchase `Resolve` at `FULFIL`: `TrigResolve`.
  - refund `Retry` at `GATEWAY_REFUND` (R3): allowed from `WAITING_HUMAN`; from `STUCK` only when `NOT EXISTS (SELECT 1 FROM job WHERE queue = 'refund.execute' AND done_at IS NULL AND (dedupe_key = 'refund:'||id OR dedupe_key LIKE 'refund:'||id||':%'))` — else `ErrNotActionable` "the refund worker is still retrying". Then: `UPDATE refund SET status = 'FAILED', call_budget = attempt_count + 5, gateway_errors = 0, updated_at = now() WHERE id = $1 AND status IN ('MANUAL_REQUIRED','APPROVED','FAILED','PROCESSING')`; `UPDATE payment_incident SET status = 'RESOLVED', resolved_at = now() WHERE type = 'REFUND_STALLED' AND status = 'OPEN' AND details->>'refundId' = $1`; `jobs.Enqueue(ctx, tx, QueueRefund, refundJobKey(id, row.Attempts+1), refundJob{RefundID: id, Attempt: row.Attempts + 1}, now)`; `TrigRetry`. `attempt_count` is never reset, so `r.Calls > 0` keeps the query-first rule.
  - refund `Retry` at `REVERT_FULFILMENT`: `fulfilment.revert_requested {orderId, lineIds: the order's REFUNDED item ids, attempt, refundKind}` with the step key; `TrigRetry`.
  - refund `Resolve` at `GATEWAY_REFUND` (R3): **only from `WAITING_HUMAN`**; from `STUCK` → `ErrNotActionable` "wait for the refund to leave the stalled state (it is still being retried and may already have been paid)". From `WAITING_HUMAN` (refund `MANUAL_REQUIRED`: the worker stopped after an answered refusal): `refundSucceeded(ctx, r, RefundResult{}, manual = true)` — status `SUCCEEDED`, `method = 'BANK_TRANSFER'`; `refundOrder` applies R3 when it must (and R7); `refund.completed` written; `refund_applied` / `refund_done` carry actor and note. At `REVERT_FULFILMENT`: `TrigResolve`. At `APPROVE`: `ErrNotActionable` (use approve / reject).
- `payments.(*Service).ApproveRefund(ctx, refundID, staff string) error` / `RejectRefund(ctx, refundID, staff, reason string) error`: `LockOrder`, refund `FOR UPDATE`; status ≠ `REQUESTED` → `ErrRefundNotRequested{Status}`; missing → `ErrRefundNotFound`. Approve: `status = 'APPROVED', approved_at = now()`, `jobs.Enqueue(… refundJobKey(id, 0) …)`, `refund.approved` (the payload `autoRefund` writes), `audit_log` row (`action` `COMMERCE_REFUND_APPROVE`, `target` refund id, `details {orderId, amount, kind}`; the insert of `commercehttp/sales.go:976`), `refund_approved` with actor. Reject: `status = 'REJECTED'`, `failure_reason = reason`, audit `COMMERCE_REFUND_REJECT`, `refund_rejected`. Both work with a nil engine.
- Routes (all `m.staffRoute`; R2), JSON errors through `api.RenderError`:

| Route | 200 body | Errors |
|---|---|---|
| `GET /v1/admin/sagas?state=&kind=&vertical=&cursor=` (`state` default `STUCK,WAITING_HUMAN`; limit 100) | `{items: [SagaView], nextCursor}` | 400 `VALIDATION_FAILED`, 503 `SAGA_DISABLED` |
| `GET /v1/admin/sagas/{id}` | `SagaView` + `steps: [StepView]` + `children: [SagaView]` | 404 `SAGA_NOT_FOUND` |
| `POST /v1/admin/sagas/{id}/retry` | the detail view after | 404; 409 `SAGA_NOT_ACTIONABLE {state, step}` with the hook's message |
| `POST /v1/admin/sagas/{id}/resolve` `{note}` (1–500 chars, required) | the detail view after | 400; 404; 409 |
| `POST /v1/admin/refunds/{id}/approve` | `{refundId, status: "APPROVED"}` | 404 `REFUND_NOT_FOUND`; 409 `REFUND_NOT_REQUESTED {status}` |
| `POST /v1/admin/refunds/{id}/reject` `{reason}` (1–500, required) | `{refundId, status: "REJECTED"}` | same |

  `SagaView{id, kind, key, orderId, parentId, vertical, state, step, pastPivot, degraded, deadlineAt, attempts, lastError, createdAt, updatedAt, finishedAt}`; `StepView{step, action, status, stepKey, replyEventId, actor, note, attempts, startedAt, finishedAt}`. Retry and resolve write `audit_log` rows `COMMERCE_SAGA_RETRY` / `COMMERCE_SAGA_RESOLVE` (with the note).

- [ ] **Step 1: Failing tests.** Go int: `TestSagaListDefaultsToHumanStates`, `TestSagaListCursor`, `TestSagaDetailTimeline`, `TestRoutesNeedStaff` (401 without `X-Dev-Staff`), `TestRoutesAnswer503WhenDark`. `TestOutboxAddAfterLock` (existing, unit) fails until the three new call sites are in `golden` and passes after. `TestRetryEmitsFulfilmentRequested` — `STUCK, FULFIL`: outbox has `fulfilment.requested` `attempt: 1` with the step key, **no** new `order.paid`; saga `RUNNING, FULFIL`, `attempts = 1`, job `saga:<id>:FULFIL:1`; audit row. `TestRetryNotActionable` — `RUNNING` saga → 409. `TestResolveNeedsNote` → 400; with a note → `COMPLETED`, step row carries actor and note, audit row. `TestStaffRetryQueriesBeforeCalling` — refund `MANUAL_REQUIRED` after 5 `refuse`; retry, run the job: the mock's call log for the reference ends `…, "query", "refund"` (the 6th refund call is preceded by a query), refund `SUCCEEDED`, saga `COMPLETED`, `call_budget = 10`. `TestStaffRetryAfterDroppedAnswerDoesNotCallAgain` — the 5th call was `drop`: after retry the query finds `SUCCEEDED`; refund calls stay 5. `TestSecondStaffRetryIsNotSwallowed` — retry, the job ends `MANUAL_REQUIRED` again (5 more `refuse`), retry again: a job with dedupe `refund:<id>:2` exists with `done_at IS NULL`, saga `attempts = 2`, `call_budget = 15`. `TestRetryStuckRefundWithLiveJobRefused` → 409, refund row untouched; `TestRetryStuckRefundWithDeadJob` (job row done with `last_error`) → accepted, the `REFUND_STALLED` incident `RESOLVED`. `TestResolveStuckRefundRefused` — saga `STUCK, GATEWAY_REFUND` (refund `FAILED`, incident open): `POST …/resolve` → 409 `SAGA_NOT_ACTIONABLE` whose message contains "stalled"; refund status, `method` and the saga row unchanged; no `refund.completed`. `TestResolveManualRefundAppliesR3` — `SALE_CANCELLED` refund of a paid, fulfilled order in `MANUAL_REQUIRED`: resolve → refund `SUCCEEDED` `BANK_TRANSFER`, order `REFUNDED`, `order.refunded` with the revert step key, refund saga `RUNNING, REVERT_FULFILMENT`. `TestApproveRefund` — `APPROVED`, job `refund:<id>`, saga `RUNNING, GATEWAY_REFUND`, step `APPROVE` `DONE` with the staff id, audit row; again → 409. `TestRejectRefund` → `REJECTED`, saga `COMPENSATED`, M1–M3 empty. Node: `pnpm test:gateway` extended — `/v1/admin/sagas`, `/v1/admin/sagas/a1/retry`, `/v1/admin/refunds/a1/approve` → `commerce` on both backoffice listeners, `null` on the buyer edge.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/commerce/commercehttp/ ./internal/payments/ -run 'Saga|Retry|Resolve|ApproveRefund|RejectRefund|Routes'`; `pnpm test:gateway`.
- [ ] **Step 3: Implement.** `go run ./backend/cmd/routes -json` lists the six routes under commerce.
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./internal/outbox/ && go test ./... && pnpm test:gateway`.
- [ ] **Step 5: Commit** — `git add backend/internal/commerce backend/internal/saga/admin.go backend/internal/payments backend/internal/orders/saga_purchase.go backend/internal/outbox/addafterlock_test.go infra/compose/nginx.conf infra/local/nginx.conf tools/gateway/routes.test.mjs` → `GO-API-149 feat(commerce): saga list, retry, resolve and refund approval routes for staff`.

### Task 16: Backoffice "Sagas" page

**Files:**
- Create: `apps/admin/src/sagas.ts`, `apps/admin/test/sagas.test.ts`.
- Modify: `apps/admin/src/main.ts` (route `#/sagas`, nav entry), `apps/admin/src/i18n.ts`, `tools/gateway/routes.test.mjs` only if the page adds a static path (it does not: hash route).

**Interfaces:** Consumes the six routes and views of Task 15. Produces (shaped like `risk.ts`): `sagasPath(filter: {state?: string; kind?: string; cursor?: string}): string`, `sagaStateLabel(state: string): string`, `sagasView(api: AdminApi, filter, hooks: {onChange: () => void}): Promise<HTMLElement>`. List with state tabs (STUCK, WAITING_HUMAN, all); per row: kind, order link (`traceHash(orderId)` from `trace.ts`), step, age, last error; a detail drawer with the step timeline and children; buttons "Thử lại" (retry), "Đã xử lý ngoài hệ thống" (resolve, asks for the note), and for a refund at `APPROVE` "Duyệt hoàn" / "Từ chối" (reject asks for the reason). A 409 shows the server's message (so the `STUCK` refund refusal of R3 is readable). Strings through `i18n.ts`.

- [ ] **Step 1: Failing tests** (`sagas.test.ts`, vitest + jsdom): `sagasPath` builds the query and omits empty filters; the view renders one row per item; "Thử lại" posts `…/retry` and calls `onChange`; resolve with an empty note does not call the API; a refund at `APPROVE` shows approve / reject and not retry; a 409 body's message is displayed; `i18n` has every key in both languages (the existing i18n test pattern).
- [ ] **Step 2: Run, expect FAIL** — `pnpm --filter admin test -- sagas`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, expect PASS** — `pnpm --filter admin test && pnpm --filter admin build && pnpm test:gateway`.
- [ ] **Step 5: Commit** — `git add apps/admin/src/sagas.ts apps/admin/src/main.ts apps/admin/src/i18n.ts apps/admin/test/sagas.test.ts` → `GO-API-149 feat(admin): Sagas page with retry, resolve and refund approval`.

### Task 17: Failpoints and the crash matrix

**Files:**
- Create: `backend/internal/platform/failpoint/failpoint.go` (+ test), `backend/internal/commerce/app/crash_int_test.go`.
- Modify (one `failpoint.Hit` line each): `orders/create.go`, `orders/expire.go`, `payments/attempt.go`, `payments/apply.go`, `payments/refund.go`, `saga/replies.go`, `saga/deadline.go`, `tickets/consumer.go`, `tickets/issue.go`, `mail/service.go`; `backend/internal/archtest/archtest.go` only if it lists platform sub-packages.

**Interfaces:**
- `failpoint.Hit(name string)` — one atomic load when nothing is armed. `failpoint.Register(name string)` (package `var _ = failpoint.Register(…)` beside each site) and `failpoint.Names() []string`. `failpoint.Arm(name string) *Trap` (tests only): the next `Hit(name)` **blocks**, closes `trap.Reached`, and stays blocked until `trap.Kill()`; after `Kill` the blocked goroutine ends with `runtime.Goexit()` (deferred functions run; nothing after the failpoint does). A `Hit` never panics: `jobs.Runner.safeCall` and `kafkax.Consumer.call` (`consumer.go:379`) recover panics and would turn a "crash" into an in-process retry.
- Names: `<site>.before_commit` (last statement inside the transaction function) and `<site>.after_commit` (first statement after the transaction returned nil) for sites `orders.create`, `orders.expire`, `payments.attempt`, `payments.apply`, `payments.refund.claim`, `payments.refund.succeeded`, `payments.refund.manual`, `saga.reply`, `saga.deadline`, `tickets.accept_paid`, `tickets.issue`, `mail.send`; plus `payments.refund.gateway_answered` (between the gateway's answer and any write).
- **Kill model** (the test's `pod` type): a pod = its own pgx pools (connections tagged `application_name = <pod id>`), job runners, consumers, relays and HTTP handlers under one context. `pod.Kill(trap)`: (1) wait for `trap.Reached`; (2) on an admin connection `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1` — an open transaction is rolled back by the server, exactly as when a process dies; (3) cancel the pod's context and close its pools; (4) `trap.Kill()`; (5) drop every in-memory object of the pod. A new pod is then built on the same databases, Kafka and mock store. For an `after_commit` point the transaction is already durable when the pod dies — that is the case being tested.

- [ ] **Step 1: Failing tests.**
  - `TestFailpointBlocksUntilKilled`, `TestHitUnarmedIsFree` (unit).
  - `TestCrashMatrix` (`crash_int_test.go`, tag `int`; `StartServiceDBs` + `StartKafka`; commerce, ticketing, notification pods on their own databases; mock gateway = `mockserver.New(t.TempDir(), …)` on `httptest`, outside every pod). Scenarios: **A** buy → pay → tickets → e-mail; **B** paid, fulfilled order → cancel show → refund → void; **C** buy → hold expires → late payment (stock free: reopen → tickets). For every name in `failpoint.Names()` and every scenario that reaches it: arm, run, `Kill`, start a fresh pod, run until no job is due and all outboxes are published (bound 90 s; deadlines are forced due by the test, not waited for — and after every `Kill` the test releases what the dead pod held, as a lease expiry would: `UPDATE job SET locked_until = now() WHERE locked_until > now()` and `UPDATE periodic_lease SET until = now()` in each service database of that pod, so a claimed `orders.cancel_show` (5 min lease) or `outbox.relay` lease does not outlast the bound). Assert: `inventory.CheckInvariants` (I1–I4, I6), `payments.CheckMoneyInvariants` (M1–M3) and `payments.CheckSagaInvariants` empty; one ticket per order item (A, C) / all tickets `VOID` (B); purchase saga `COMPLETED` (A, C) and, in B, refund saga `COMPLETED`; mock `GET /calls` `refund == 1` for B's refund; exactly one `order.paid`, one `tickets.issued`, at most one `order.refunded` per order. **Coverage rule:** after the whole matrix, every name of `failpoint.Names()` must have reached `trap.Reached` at least once; the test fails listing the names that never fired.
  - `TestRefundRecallAfterCrashRefundsOnce` — scenario B with the mock scripted `refund: ["drop"]` and `payments.refund.gateway_answered` armed: after the restart the job queries, finds `SUCCEEDED`, completes; call log `["refund","query"]`, `refund == 1`.
  - End-to-end named cases: `TestDuplicatePaymentEndToEnd` — order `PAID`, tickets `VALID`, RefundSaga `COMPLETED` at R2, no `order.refunded`, no `fulfilment.reverted`; `TestLatePaymentWithoutStockEndToEnd` — refund, no `APPLY` / `REVERT_FULFILMENT` step rows; `TestRefundBeforeIssueEndToEnd` (R7) — ticketing pod stopped, pay, cancel show, refund, start ticketing: purchase `COMPENSATED`, refund saga `COMPLETED` (ticketing answered `fulfilment.reverted`), no tickets, nothing `STUCK`; `TestUnknownSagaReplyParksInDLQ`.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test ./internal/platform/failpoint/ && go test -tags int ./internal/commerce/app/ -run 'CrashMatrix|RecallAfterCrash|EndToEnd|UnknownSagaReply' -timeout 60m`.
- [ ] **Step 3: Implement** the package and the sites; a defect the matrix finds is fixed in its owning package with a regression test beside the code.
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./...` (whole int suite once).
- [ ] **Step 5: Commit** — `git add backend/internal/platform/failpoint backend/internal/commerce/app/crash_int_test.go backend/internal/orders backend/internal/payments backend/internal/saga backend/internal/tickets backend/internal/mail` → `GO-API-149 test(saga): failpoints and crash matrix; refund re-call after a crash refunds once`.

### Task 18: Throwaway stack and the `STUCK` chaos case

**Files:**
- Create: `e2e/chaos/ch21-saga.spec.ts`; uncommitted `.dev/saga/override.yml`.
- Modify: `e2e/chaos/README.md`, `docs/system/testing.md` (the throwaway recipe).

**Interfaces:**
- `.dev/saga/override.yml` (never committed): for every service of `docker-compose.yml` that has `ports`, `ports: !override` with each host port + 10000 (`18080:80`, `18081:8081`, `13000:3000`, `14020:4020`, `15441:5432`, `15442:5432`, `15443:5432`, `16432:6432`, `16379:6379`, `29092:19092`, `19001:8333`, `18090:80`, `29000:9000`, `28123:8123`); for every service with `image: dticket-<x>:local`, `image: dsaga-<x>:local`; and on `kafka`: `environment: { KAFKA_ADVERTISED_LISTENERS: "INTERNAL://kafka:9092,EXTERNAL://127.0.0.1:29092,BROKER://kafka:9095,K8S://kafka.dticket-saga.orb.local:9094" }` (without it a host client bootstrapping on 29092 is redirected to the live broker on 19092).
- Start: `SAGA_CUTOFF=2026-01-01T00:00:00Z docker compose -p dticket-saga -f docker-compose.yml -f docker-compose.scale.yml -f .dev/saga/override.yml --profile full up -d --build --wait --scale kafka-init=0`, then `… run --build --rm kafka-init`. Check before anything else: `docker compose -p dticket-saga … port kafka 19092` prints `127.0.0.1:29092`, and `docker ps --filter name=dticket-full- --format '{{.Status}}'` is unchanged from before the start. Stop with `docker compose -p dticket-saga … stop` (volumes stay; the owner removes them).
- e2e env block `<env>`: `E2E_COMPOSE_PROJECT=dticket-saga E2E_COMPOSE_FILES=docker-compose.yml,docker-compose.scale.yml,.dev/saga/override.yml E2E_IMAGE_PREFIX=dsaga E2E_BASE_URL=http://localhost:18080 E2E_ADMIN_URL=http://localhost:18081 E2E_QUEUE_URL=http://localhost:13000 E2E_IDENTITY_URL=http://127.0.0.1:14020 E2E_CDN_URL=http://localhost:18090 E2E_S3_URL=http://localhost:19001`.
- `ch21-saga.spec.ts` (project `chaos`; refuses to run unless `E2E_COMPOSE_PROJECT` is set and is neither `dticket-full` nor `dticket`): buy and pay with MOCK while the `ticketing` service of that project is stopped; after the down time (`CH21_FULL=1` → 10 min, default 6 min — both cross the 5 min deadline) `GET /v1/admin/sagas?state=STUCK` lists the order and `dticket_saga_stuck{kind="purchase",step="FULFIL"}` ≥ 1 on commerce's metrics; start ticketing; within 2 min the saga is `COMPLETED`, the buyer has tickets, the list no longer shows it. With `CH21_FULL=1` it also asserts the gauge stayed ≥ 1 for 5 consecutive minutes (the alert's `for: 5m`).

- [ ] **Step 1: Write** the spec and the override; `pnpm exec playwright test --project chaos --list --grep CH-21` lists it.
- [ ] **Step 2: Run on the throwaway stack** — start as above; `E2E_CHECKOUT=1 <env> pnpm exec playwright test --project checkout`; `E2E_CHAOS=1 <env> pnpm exec playwright test --project chaos --grep 'CH-16|CH-17|CH-19|CH-20|CH-21'` (never CH-01 / CH-14: they `FLUSHALL`); `E2E_SCALE=1 <env> pnpm exec playwright test --project scale` (unchanged specs: they check the database only; the README's manual refund count, Task 8, is not part of this run). All green; then **the exit run** `CH21_FULL=1 E2E_CHAOS=1 <env> pnpm exec playwright test --project chaos --grep CH-21` (R6). Stop the project.
- [ ] **Step 3: Commit** — `git add e2e/chaos/ch21-saga.spec.ts e2e/chaos/README.md docs/system/testing.md` → `GO-API-149 test(e2e): CH-21 ticketing down past the fulfilment deadline; throwaway stack recipe`.

### Task 19: k6 gate (controller window)

**Files:** Modify `docs/benchmarks/2026-12-10-pre-saga-baseline.md` (append the gate section).

**Interfaces:** Consumes `.dev/saga/base-bin` (Task 1 Step 3), `SKIP_BUILD` / `BIN_DIR`, `checkout_ipn_ms`.

- [ ] **Step 1: Prepare without the window.** `cd backend && go build -o ../.dev/saga/head-bin/ ./cmd/queue ./cmd/identity ./cmd/catalog ./cmd/commerce ./cmd/ticketing ./cmd/notification`. Confirm `.dev/saga/base-bin/commerce` exists.
- [ ] **Step 2: STOP and hand back to the controller for the window (R1).** Inside the window only, three interleaved pairs (base, HEAD, base, HEAD, base, HEAD), each: `SKIP_BUILD=1 BIN_DIR=$PWD/.dev/saga/<base-bin|head-bin> [SAGA_CUTOFF=2026-01-01T00:00:00Z for HEAD] bash tools/loadtest/wr/run-stack.sh` → `CAPACITY=1000 RUN_TAG=<base|saga>-<n> pnpm load wr-checkout --summary-trend-stats "avg,p(95),p(99)"` → `bash tools/loadtest/wr/stop-stack.sh`. (`run-stack.sh` re-seeds with HEAD migrations each time; the base binaries run on that schema, which is the rollback claim.) After the last run tell the controller the window can close.
- [ ] **Step 3: Verdict.** Pass when median(HEAD) ≤ 1.05 × median(base) for each of `checkout_hold_ms p(95)`, `checkout_hold_ms p(99)`, `checkout_ipn_ms p(95)`; every run sold 1 000 with clean invariants; and after each HEAD run the bench database had `count(*) FROM commerce.saga WHERE kind = 'purchase'` ≥ the orders created (read through `tools/dev/servicedb.mjs`'s owner client while the stack was up, inside the window). A failure is a finding to fix against the round-trip budget of Global Constraints, not a threshold to move; a fix needs a new window.
- [ ] **Step 4: Record and commit** — the six medians, the Task 1 Step 5 medians beside them, the verdict. `git add docs/benchmarks/2026-12-10-pre-saga-baseline.md` → `GO-API-149 docs(benchmarks): saga hot-path gate against the pre-saga baseline`.

### Task 20: Runbook, alert rules, system docs

**Files:**
- Create: `ops/runbooks/sagas.md`.
- Modify: `docs/system/operations.md` (env `SAGA_CUTOFF`, `MOCK_GATEWAY_*`; jobs `saga.deadline`, `saga.sweep`; metrics; alert rule table; go-live conditions — condition 10 "refund re-call after pod death": closed for the mock, **open** for the sandbox; "manual-refund flow": **closed in dev, open in prod pending P1** (R2)), `docs/system/flows.md`, `docs/system/data-model.md` (`saga`, `saga_step`, `outbox.headers`, `refund.call_budget`), `docs/system/modules.md` (`internal/saga`, `cmd/mockgateway`), `docs/system/testing.md` (crash matrix and its kill model, CH-21), `docs/system/idempotency.md` (step key vs job dedupe key), `ops/runbooks/payments.md` (link: `MANUAL_REQUIRED` → sagas runbook), `ops/runbooks/dlq-replay.md` (group `commerce.saga-replies`).

**Content the runbook must contain (exact):**
1. **Introduction order** (§10.4), as commands:
   1. migrate (`commerce` 00004–00005, others 00002) **and apply the topic table**: the `kafkatopics` Job (`kafkatopics ensure`; compose: `kafka-init`). Verify `kafkatopics list` shows `dticket.commerce.fulfilment.v1` and `dticket.dlq.commerce.saga-replies.v1`. Do not continue otherwise: a reply row on a missing topic parks and holds back that order's `tickets.issued`.
   2. roll out ticketing and notification; verify a new order produces `fulfilment.completed` and `email.sent` records.
   3. set `SAGA_CUTOFF` to a timestamp **later than the moment the last pre-saga commerce pod will have stopped** (now + rollout time + 5 min; a future value is accepted and nothing is written before it) and roll out commerce.
   4. after the cutoff (database clock): `commerce -backfill-sagas` (it refuses earlier; it never touches an existing saga row).
   5. `ticketing -backfill-fulfilment -since <SAGA_CUTOFF>`.
   6. check: `dticket_saga_unexpected_total` flat; `GET /v1/admin/sagas` shows no order created before the cutoff except refunds that genuinely await a human; consumer lag of `commerce.saga-replies` returns to 0; the next hourly invariant run logs no S1–S3.
   - **Rollback:** roll the image back (additive schema), or unset `SAGA_CUTOFF` (dark; rows stay; replies accumulate ≤ 7 days). **Re-enabling is not "set it back":** choose a **new** cutoff (later than now), roll out, then re-run both backfills (4 and 5) — orders created while dark are then pre-cutoff and handled silently; with the old cutoff they would raise P1s and S1/S2 violations. Rows that were open when the saga went dark are not repaired by anything automatic (the backfill never touches an existing row, R10): after re-enabling, go through `GET /v1/admin/sagas?state=RUNNING,STUCK,WAITING_HUMAN` for sagas last updated before the dark period and resolve or retry each by hand.
2. **Alerts** (also added to the rule table of `operations.md`; gauges are per replica → `max()`): `max(dticket_saga_stuck) > 0` for 5 min → P1; `max(dticket_saga_waiting_human_oldest_seconds) > 14400` → P2; `increase(dticket_saga_unexpected_total[5m]) > 0` → P1; `increase(dticket_kafka_dlq_total{group="commerce.saga-replies"}[5m]) > 0` → P1; broker lag of group `commerce.saga-replies` > 0 for 60 s → P2 (§15); logs `alert=P1` "saga: unexpected state" and "saga: remote step refused" (a `revert_refused`: a checked-in ticket was refunded).
3. **Procedures**: paid order without tickets (`STUCK, FULFIL`: check ticketing health and its DLQ, then Retry; `WAITING_HUMAN, FULFIL`: read `last_error` — `NO_SIGNING_KEY` → fix keys then Retry); refund `WAITING_HUMAN, GATEWAY_REFUND` (= `MANUAL_REQUIRED`: Retry when the refusal was transient — 5 more calls, query first; Resolve with the bank reference **only after** paying it out by hand); refund `STUCK, GATEWAY_REFUND` (the worker is still retrying hourly: **neither resolve nor pay by hand** — the gateway may already have paid; fix the gateway connection, wait for success or `MANUAL_REQUIRED`; Retry is offered only when its job is dead); refund `WAITING_HUMAN, APPROVE` (approve / reject); `revert_refused`; purchase `COMPENSATED` at `FULFIL` (refunded before tickets were issued: nothing to do); purchase `STUCK` / `WAITING_HUMAN, FULFIL` with `ORDER_NOT_ISSUABLE:PARTIALLY_REFUNDED` (a **partial** refund landed before the tickets were issued; ticketing issues only `PAID` / `FULFILLED` orders, `tickets/snapshot.go:46`, so the remaining lines will never be issued automatically — rare: a `SALE_CANCELLED` refund is partial only when a staff refund was pending, `cancel_show.go:258`; decide with finance whether to refund the rest, then Resolve with a note); replaying `dticket.dlq.commerce.saga-replies.v1`.
4. **Sandbox once-only proof** (owner-run, §14 / §16): with VNPay sandbox credentials in `.env` and the refund API enabled, on a throwaway stack: pay one order, cancel its show, `docker kill` the commerce container of that stack within 2 s of the refund call claim, start it, then compare the gateway portal's refund list (one refund) with `commerce.refund.attempt_count` and the saga row. Record the result under go-live condition 10.

- [ ] **Step 1: Write** the runbook and the doc changes (docs/system files are Vietnamese: keep their language and table shapes).
- [ ] **Step 2: Verify** — `for n in dticket_saga_open dticket_saga_step_seconds dticket_saga_stuck dticket_saga_waiting_human_oldest_seconds dticket_saga_compensations_total dticket_saga_unexpected_total SAGA_CUTOFF MOCK_GATEWAY_URL backfill-sagas backfill-fulfilment saga.deadline saga.sweep call_budget; do grep -rq -- "$n" backend || echo "MISSING $n"; done` prints nothing; `git status --short docs/system/diagrams` shows no staged file.
- [ ] **Step 3: Commit** — `git add ops/runbooks/sagas.md ops/runbooks/payments.md ops/runbooks/dlq-replay.md docs/system/operations.md docs/system/flows.md docs/system/data-model.md docs/system/modules.md docs/system/testing.md docs/system/idempotency.md` → `GO-API-149 docs(system): saga runbook, alert rules, introduction order`.

### Task 21: `catalog.sale_command` — durable driver of stop / resume / cancel

Replaces "the admin presses again" (§10.1, §10.3 last paragraph). The drift job (`catalogadmin/drift.go`) stays as the backstop. **Not dark:** unlike the saga, this is live as soon as catalog is deployed (no flag); its rollback is the image (the table is additive and ignored by the previous image).

**Files:**
- Create: `backend/migrations/catalog/00003_sale_command.sql`, `backend/internal/catalogadmin/salecommand.go`, `salecommand_int_test.go`.
- Modify: `backend/internal/catalogadmin/handler.go` (`transition` when `command != nil`; `cancelShow`), `backend/cmd/catalog/main.go` (register the job beside `RegisterDrift`), `docs/system/architecture.md` (section "Nhất quán ngừng bán và huỷ"), `docs/system/operations.md` (jobs table).

**Interfaces:**
```sql
CREATE TABLE catalog.sale_command (
  id uuid PRIMARY KEY, event_id uuid NOT NULL, show_id uuid,
  kind text NOT NULL CHECK (kind IN ('STOP','RESUME','CANCEL_EVENT','CANCEL_SHOW')),
  state text NOT NULL CHECK (state IN ('REQUESTED','COMMERCE_DONE','DONE')),
  args jsonb NOT NULL DEFAULT '{}', staff_id text NOT NULL,
  attempts int NOT NULL DEFAULT 0, last_error text,
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now());
CREATE INDEX sale_command_open ON catalog.sale_command (event_id, created_at) WHERE state <> 'DONE';
```
- `type saleCommand struct{ ID, EventID, ShowID, Kind, State, StaffID string; Args saleArgs }` (`saleArgs{Reason string; CancelEvent bool; ShowIDs []string}`).
- `func (m *Module) runSaleCommand(ctx context.Context, c saleCommand) error` — the caller holds `saleLock(c.EventID)`. `REQUESTED`: call commerce (`m.saleCall` with the kind's RPC; every RPC is a no-op success when repeated) → `UPDATE … state = 'COMMERCE_DONE'` (its own statement, committed). `COMMERCE_DONE`: catalog's transaction — the closure the route runs today, moved into per-kind functions `applyStop`, `applyResume`, `applyCancelEvent`, `applyCancelShow(ctx, t pgx.Tx, c saleCommand) error` — ending with `UPDATE sale_command SET state = 'DONE'` **in that transaction**. A commerce answer below 500 or a catalog refusal (`badTransition`, `SHOW_NOT_EDITABLE`) deletes the row and is returned. A 5xx / timeout leaves the row and is returned (the route still answers 503).
- Route flow: `saleLock` → `m.redriveEvent(ctx, eventID)` (finish this event's open commands, oldest first) → today's status checks → insert the row `REQUESTED` (committed before the gRPC call) → `runSaleCommand`.
- Job: `r.Every("catalog.sale_command", 30*time.Second, m.RedriveSaleCommands)` — events with an open command older than 30 s; per event `saleLock` (busy → skip) → `redriveEvent`; each failure increments `attempts`, stores `last_error`, logs ERROR `alert=P1` from the 5th. Gauge `dticket_catalog_sale_command_open` (rows not `DONE` older than 60 s).

- [ ] **Step 1: Failing tests** (tag `int`, fixtures of `stopsale_int_test.go` / `salestate_drift_int_test.go` with an in-process `LocalSaleState`). `TestSaleCommandHappyPath`. `TestCrashAfterCommerceCommit` — the catalog transaction made to fail once: route error, row `COMMERCE_DONE`; `RedriveSaleCommands` → catalog `SOLD_OUT`, row `DONE`, one `catalog.event.sale_stopped`. `TestCrashBeforeCommerceAnswer` — the RPC times out after commerce committed: row `REQUESTED`; redrive calls commerce again (no-op success) and finishes. `TestCommerceRefusalDeletesRow`. `TestNewCommandFinishesOlderFirst` — an open STOP, then RESUME: STOP completed, then RESUME; on sale on both sides, both rows `DONE`. `TestCancelShowDriven` — cancel of the last show with `CancelEvent`, crash between the commits, redrive → show and event `CANCELLED`, `orders.cancel_show` queued once. `TestRedriveSkipsBusyEvent`. `TestSaleCommandDDL` — the CHECK lists equal the Go constants.
- [ ] **Step 2: Run, expect FAIL** — `cd backend && go test -tags int ./internal/catalogadmin/ -run 'SaleCommand|Crash|Refusal|OlderFirst|CancelShowDriven|Redrive'`.
- [ ] **Step 3: Implement.** The HTTP answers of the four routes are unchanged (`stopsale_int_test.go`, `state_int_test.go`, `apps/admin/e2e/stop-sale.spec.ts` are the proof).
- [ ] **Step 4: Run, expect PASS** — Step 2; `go test ./... && go test -tags int ./internal/catalogadmin/... ./internal/orders/... ./cmd/catalog/... ./migrations/...`.
- [ ] **Step 5: Commit** — `git add backend/migrations/catalog/00003_sale_command.sql backend/internal/catalogadmin backend/cmd/catalog docs/system/architecture.md docs/system/operations.md` → `GO-API-149 feat(catalog): sale_command durable driver re-drives unfinished stop, resume and cancel`.

---

## P3 saga exit checklist

- [ ] `go test ./...` and `go test -tags int ./...` green (Task 17 Step 4).
- [ ] Crash matrix green with every failpoint fired at least once; `TestRefundRecallAfterCrashRefundsOnce` green (Task 17).
- [ ] Throwaway stack: checkout, scale, CH-16/17/19/20/21 green, **and CH-21 with `CH21_FULL=1`** (10 min, spec §14) (Task 18).
- [ ] k6 gate verdict "pass" recorded (Task 19; controller window).
- [ ] Open, recorded as such in `operations.md`: sandbox once-only proof (owner); "`MANUAL_REQUIRED` staff flow" in prod pending P1 (R2); role `finance` / fresh `auth_time` (P1).

## Review 1: findings not applied

| Finding | Evidence / reason |
|---|---|
| Minor "commit trailer says Claude Fable 5.2; align with Opus 5.5" | Overruled by the controller's R9: the trailer stays `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>` |
| I-15 (b), in part: "nginx and gateway tests" in the second half of the split | Applied as a split (Tasks 15 / 16), but the two nginx `location` blocks and the `routes.test.mjs` rows stay in Task 15 with the routes. `tools/gateway/routes.test.mjs` (header comment, lines 1–5) checks **every route of every service's chi router** against the nginx tables; `/v1/admin/` on the backoffice listeners falls through to catalog (`infra/compose/nginx.conf:297`). Mounting the six commerce routes without their locations makes `pnpm test:gateway` red between the two commits, against "each task leaves deployable code". Task 16 keeps the admin page and its tests. Needs the controller's confirmation |
| I-5, literally "skip the step-row read before the pivot" | Applied as a budget with one refinement: the step rows are read only for triggers that can cross or follow the pivot, and then inside batch 1 (zero extra round trips, the saga id being deterministic). Skipping the read at the pivot itself would break convergence rule 3 for a reopened saga |

Everything else in review 1 was verified against the code (`kafkax/consumer.go:219` topic start, `:379` panic recovery; `refund.go:92` once-ever incident, `:208–211` query-first and error reset; `run-stack.sh:48` unconditional build; `issue.go:109`; `handler.go:390`; `docker-compose.yml:145` advertised listener; `apply_int_test.go:240`) and applied.

## Self-review (re-run after review 1, 2026-12-10)

### 1. Spec coverage

**§10.3 PurchaseSaga transitions**

| Spec row | Implemented | Tested |
|---|---|---|
| — → `RUNNING, HOLD` on `ordering.Create` | Task 9 | `TestCreateHotPath` |
| `HOLD` → `PAYMENT_ATTEMPT` on attempt insert | Task 11 | `TestAttemptMovesToPaymentAttempt` |
| pre-pivot → `COMPENSATED`: hold expired / customer cancel / 5 failed attempts / cancel-show on pending | Tasks 9, 11 | `TestExpiryCompensates`, `TestCancelCompensates`, `TestFifthFailureCompensates`, `TestCancelShowPendingCompensates` |
| pre-pivot → `RUNNING, FULFIL`, `past_pivot`, deadline armed | Task 11 | `TestCaptureArmsFulfil`, `TestApplyStormOneCapture` |
| pre-pivot, sale cancelled → `COMPENSATED` + child | Task 11 | `TestSaleCancelledCompensatesWithChild` |
| `COMPENSATED` → `RUNNING, FULFIL` (reopen) | Tasks 4 (rule 5), 11 | `TestLateCaptureReopensSaga`, `TestExpiryRacesIPN` |
| `COMPENSATED` stays + child | Task 11 | `TestLateWithoutStockKeepsCompensated`, `TestLateReviveConflictKeepsCompensated` |
| post-pivot / `COMPLETED` + another success → unchanged + child | Tasks 10, 11 | `TestDuplicatePaymentLeavesPurchaseSaga`, `TestDuplicateRefundCompletesAtR2`, `TestDuplicatePaymentEndToEnd` |
| any + amount mismatch → unchanged; child in `APPROVE` only when received > 0 | Task 10 | `TestAmountMismatchChildWaitsForApproval` |
| `FULFIL` + `fulfilment.completed` → `COMPLETED` | Tasks 9, 12 | `TestPurchaseTable`, `TestReplyCompletes`, `TestCrashMatrix` |
| `FULFIL` + deadline → `STUCK`; later reply completes | Task 13 | `TestDeadlineSticks`, CH-21 |
| `fulfilment.failed` → `WAITING_HUMAN` | Tasks 6, 9, 12 | `TestFailedOnLastAttempt`, `TestReplyFailedThenCompleted` |
| staff retry / resolve | Task 15 | `TestRetryEmitsFulfilmentRequested`, `TestResolveNeedsNote` |
| (R7, not in the spec table) full refund at `FULFIL` → `COMPENSATED`; late reply no-op | Tasks 9, 10, 12 | `TestFullRefundBeforeFulfilmentCompensatesPurchase`, `TestPartialRefundLeavesPurchaseAtFulfil`, `TestLateCompletedDoesNotReopen`, `TestRefundBeforeIssueEndToEnd` |

**§10.3 RefundSaga**

| Spec row | Implemented | Tested |
|---|---|---|
| R1 automatic kinds | Task 10 | `TestAutoRefundStartsChild` |
| R1 staff for `AMOUNT_MISMATCH`; rejected → `COMPENSATED`; 4 h alert | Tasks 10, 15, 20 | `TestApproveRefund`, `TestRejectRefund`; alert rule |
| R2 query before re-call | existing code + Task 15 retry | `TestRefundRecallAfterCrashRefundsOnce`, `TestStaffRetryQueriesBeforeCalling`, `TestStaffRetryAfterDroppedAnswerDoesNotCallAgain` |
| R2 5 answered refusals / permanent / no adapter → `WAITING_HUMAN` | Task 10 | `TestFiveAnsweredRefusalsWaitForHuman`, `TestPermanentRefusalWaitsForHuman` |
| R2 63 min of errors → `STUCK` | Task 10 | `TestSevenGatewayErrorsStick`, `TestStalledAgainAfterIncidentResolved` |
| R3 only for the paid attempt of a `PAID`-family order, same tx | Task 10 | `TestSaleCancelledRefundAppliesAndAwaitsRevert` |
| R4 reply; refused → `WAITING_HUMAN` (P1); 5 min → `STUCK` | Tasks 5 (P1 log), 6, 10, 12, 13 | `TestRefundEmitsReverted`, `TestRefundOfCheckedInIsRefused`, `TestReplyFailedThenCompleted` (log), `TestDeadlineSticks` |
| `COMPLETED` at R2 for the other kinds; no `order.refunded` | Task 10 | `TestDuplicateRefundCompletesAtR2`, `TestSaleCancelledOfCancelledOrderCompletesAtR2`, `TestLatePaymentWithoutStockEndToEnd` |
| Replies topic, `email.*`, group, DLQ after 5 | Tasks 3, 6, 7, 12 | `TestTopicsHaveFulfilment`, `TestReplyUnknownOrderGoesToDLQ` |
| Commands: retries only, order topic, ignored by other groups, answered idempotently | Tasks 3, 6, 15 | `TestOtherGroupsIgnoreFulfilmentCommands`, `TestRequestedRetryAnswersWithoutIssuingTwice` |
| SaleCommand | Task 21 | its tests |
| BlockCustomer (identity) | **gap, by scope** (header) | — |
| `orders.cancel_show` stays a job; each refund a RefundSaga | Task 10 | `TestSaleCancelledRefundAppliesAndAwaitsRevert` |

**§10.4 bullets**

| Bullet | Task | Test |
|---|---|---|
| DDL | 4 | `TestDDLMatchesConstants`, `TestSagaTablesGranted` |
| Same tx; never fails a domain transition; implied upsert + `last_error`; metric + P1 | 5, 11 | `TestAdvanceSQLErrorKeepsDomainTx` (asserts `last_error`), `TestAdvanceErrorClasses`, `TestApplyCommitsOnUnexpectedSaga`, `TestPostCutoffMissingRowIsUnexpected` |
| CHECK violation impossible | 4 | `TestDDLMatchesConstants`, `TestValidate` |
| Lock order; consumer and deadline job lock orders first | 5, 12, 13, 14 | `TestReplyLocksOrderBeforeSaga`, `TestAdvancePropagatesLockTimeout`, `TestChildInsertDoesNotBlockParentLock`, `TestBackfillDoesNotBlockHotPath` |
| Hot-path cost | 5, 9, 11, 19 | `TestRoundTrips`, `TestCreateHotPath`, `TestApplyHotPathBudget`; k6 gate |
| Oversell stays inside commerce | no inventory change | `TestCrashMatrix` (I1–I6) |
| Keys; `saga.attempts` incremented by every re-arm or retry | 4 (rule 4), 5, 13, 15 | `TestAdvanceRules`, `TestRearmedDeadlineNotSwallowed`, `TestSecondStaffRetryIsNotSwallowed` |
| Fencing by `claim_token`; handler re-reads under lock | 13 | `TestTimerFencedByClaimToken`, `TestStaleDeadlineIsNoOp` |
| Replies deduplicated by inbox | 12 | `TestReplyDuplicateEvent` |
| Out of order / duplicates converge; unknown saga → DLQ | 4, 12 | `TestAdvanceConvergesProperty`, `TestReplyBeforeStepReached`, `TestReplyUnknownOrderGoesToDLQ`, `TestReplyForeignStepKeyGoesToDLQ` |
| Introduction (1)–(5), incl. replies consumed between steps 3 and 4; the Cutoff matrix | 2+3+4 (1), 6+7 (2), 5+9–13 (3), 14 (4, 5), 20 | `TestInScope`, `TestGateWritesNothing`, `TestPreCutoffIsAlwaysSilent`, `TestCutoffMatrix`, `TestCutoffBoundary`, `TestCreateUsesStoredCreatedAt`, `TestRefundCutoffMatrix`, `TestApplyOnPreCutoffOrderIsSilent`, `TestReplyCutoffMatrix`, `TestRepliesBeforeBackfillThenSweep`, `TestBackfillSagasByStatus`, `TestBackfillLeavesLiveRowsUntouched`, `TestBackfillFulfilmentSince`, `TestBackfillLeavesNoPreCutoffStuck` |
| Invariants consider only orders paid after the cutoff (S1 on `paid_at`, R12) | 14 | `TestSagaInvariants` (one case per matrix row; out-of-scope shapes → nothing) |

**§10.5 and §15**

| Item | Task | Test |
|---|---|---|
| `GET /v1/admin/sagas`, `GET …/{id}` | 15 | `TestSagaListDefaultsToHumanStates`, `TestSagaListCursor`, `TestSagaDetailTimeline` |
| `POST …/retry` | 15 | `TestRetryEmitsFulfilmentRequested`, `TestStaffRetryQueriesBeforeCalling`, `TestSecondStaffRetryIsNotSwallowed` |
| `POST …/resolve {note}`, audited | 15 | `TestResolveNeedsNote`, `TestResolveManualRefundAppliesR3`, `TestResolveStuckRefundRefused` — **gap:** fresh `auth_time` (R2, P1) |
| `POST /v1/admin/refunds/{id}/approve|reject` | 15 | `TestApproveRefund`, `TestRejectRefund` |
| Role `finance` | **gap** (R2, P1) | `TestRoutesNeedStaff` covers authentication only |
| Backoffice page | 16 | `sagas.test.ts` |
| `dticket_saga_open`, `_stuck`, `_waiting_human_oldest_seconds` | 13 | `TestGauges` |
| `dticket_saga_step_seconds`, `_compensations_total`, `_unexpected_total` | 5 | `TestReplyCompletes`, `TestCancelCompensates`, `TestPostCutoffMissingRowIsUnexpected` |
| Alerts: stuck 5 min P1; human > 4 h P2; lag alert of the new group (§15) | 20 | Task 20 Step 2; CH-21 `CH21_FULL=1` holds the gauge ≥ 5 min (no rule file exists in the repo: rules are the table in `operations.md`) |
| Invariant replacing I5 | 14 | `TestSagaInvariants` |

**§16 P3 saga exit criteria**

| Criterion | Where |
|---|---|
| Crash matrix and the named saga cases green | Task 17 (+ Tasks 10–15) |
| Refund re-call once-only — mock | Task 17 `TestRefundRecallAfterCrashRefundsOnce` |
| … — sandbox | **gap:** owner-run procedure, Task 20 |
| Every order paid after the cutoff has a saga row; no pre-cutoff order `STUCK` | Task 14 |
| `MANUAL_REQUIRED` has a staff flow | Task 15 — closed in dev, open in prod pending P1 (R2) |
| k6 within 5 % | Tasks 1, 19 (controller windows) |
| Chaos: ticketing down 10 min → `STUCK` → recovery | Task 18, exit run with `CH21_FULL=1` |
| `outbox.headers`, `commerce.fulfilment`, durable mock, backoffice page, `catalog.sale_command` | Tasks 2, 3, 8, 16, 21 |

§14 named cases: hold expiry races IPN (`TestExpiryRacesIPN`); duplicate payment refunded (`TestDuplicatePaymentEndToEnd`); late payment without stock (`TestLatePaymentWithoutStockEndToEnd`); 5 answered refusals (`TestFiveAnsweredRefusalsWaitForHuman`); unexpected saga state inside `Apply` (`TestApplyCommitsOnUnexpectedSaga`); re-armed deadline (`TestRearmedDeadlineNotSwallowed`); staff retry answered without issuing twice (`TestRetryEmitsFulfilmentRequested` + `TestRequestedRetryAnswersWithoutIssuingTwice`); duplicate / reordered replies (`TestReplyDuplicateEvent`, `TestReplyBeforeStepReached`); unknown saga (`TestReplyUnknownOrderGoesToDLQ`); property test (`TestAdvanceConvergesProperty`); backfill (`TestBackfillLeavesNoPreCutoffStuck`); chaos (CH-21); outbox headers reach the record (`TestRelayCopiesAllowedHeaders`).

### 2. Type consistency

Re-read every Interfaces block against its consumers after the renumbering:
- `Domain.PaidAt`, `Event.Reply *StepWrite`, `Definition.Implied(d, steps, cutoff)`, `Definition.After` — declared in Task 4; used by Tasks 5 (writes, `After` call), 9 / 10 (`Implied`), 12 (`Reply`), 13 (`After`), 14 (`TrigReconcile`).
- `saga.Querier`, `saga.ErrNotFound`, `saga.Get`, `saga.Exists` — declared in Task 5; used by Tasks 12, 13, 15. `saga.ErrNotActionable`, `saga.List`, `saga.OrderKey` — Task 15. `saga.NoteStep` — Task 14. `saga.AdvanceForTest` — Task 4 (file `testing.go`), used by Tasks 9, 10.
- `orders.PurchaseDomain(o, status, facts)` — three parameters everywhere (Tasks 9, 10, 11); `orders.Order.CreatedAt` / `.PaidAt` added in Task 9 and read by `RefundDomain`, `RefundCreated` (Task 10).
- `orders.TrigRefundApproved` / `TrigRefundRequested` declared in Task 9's const block; `orders.RefundCreated` added to `orders/saga_purchase.go` by Task 10, whose Files list names that file; `payments` aliases the two triggers.
- All step and trigger constants are individually typed (`saga.Step` / `saga.Trigger`); `Replies` literals use `saga.StepDone` / `saga.StepFailed`.
- `refundJob{RefundID, Attempt}` and `refundJobKey` (Task 10) are what Task 15's retry and approve use; `ExtraCalls` no longer exists anywhere; the budget is `refund.call_budget` (Task 4 DDL, Task 10 read, Task 15 write).
- `payments.Mock.Script(ref, refund, query []string)` (Task 8) matches its uses in Tasks 10, 15, 17; the ordered `log` of `GET /calls` is what `TestStaffRetryQueriesBeforeCalling` and `TestRefundRecallAfterCrashRefundsOnce` read; `mockserver.New` (Task 8) is what Task 17 mounts.
- `failpoint.Hit / Register / Names / Arm → *Trap{Reached, Kill}` — Task 17 only.
- Cross-references checked: Task 13 says the `After` call is Task 5's; Task 6 / Task 3 / Task 20 agree on topics-before-emitters; Tasks 1 and 19 agree on `.dev/saga/base-bin`, `SKIP_BUILD`, `BIN_DIR`; Review Focus pins name the tasks that own them.
One inconsistency found in this pass and fixed: Task 8 kept handler and store inside `cmd/mockgateway` (package `main`, not importable) while Task 17 mounts the mock in-process — they now live in `internal/payments/mockserver` (`mockserver.New`), and Task 8's Files, Interfaces and commit list agree.

Review 2 pass (R10–R12): `Domain.CreatedAt` now means "the saga's own domain row", so every constructor was re-read — `PurchaseDomain(o, status, facts)` (order's `created_at`; `insertOrder` fills `o.CreatedAt` from `RETURNING`, signature unchanged; `markPaid` sets `o.PaidAt` from `readSnapshot`), `RefundDomain(refundID, status, refundCreatedAt, o, facts)`, `RefundCreated(…, status, refundCreatedAt)`, `insertRefund → (id, createdAt, err)` and `refundRow.CreatedAt` (Task 10; the former `OrderCreatedAt` is gone), the two `Load` functions (they read the row, so they have both timestamps). `saga.InScope` and `Event.Ensure` are declared in Task 4 and used by Tasks 5, 10, 12, 14. `BackfillReport` lost `Reconciled`. No task still compares the cutoff with a Go clock: the engine's `Now` is used only for deadlines and `finished_at`; the backfill's "not before the cutoff" check is `SELECT now()`. One deliberate difference from the spec's letter, ruled as R14 and stated in the matrix: a pre-cutoff order that is cancelled or expires **without ever being paid** gets no row before the backfill (the spec would create a `COMPENSATED` row silently); nothing reads such a row.

Review 3 pass: Task 12 step 5 no longer contradicts the Cutoff matrix for a reply whose key names a row that does not exist (Task 10 states that the key is always written when the engine is enabled; `TestReplyCutoffMatrix` has the case); Task 15 owns its three new `golden` entries; Task 8's Postgres-backed test carries tag `int`; Task 9 needs no injectable clock; Task 18 no longer claims a scale check nobody writes; the Step 2 filters of Tasks 6, 9, 10, 12 select every test their Step 1 names.

### 3. Proportion

21 tasks (review 1 split two and R7 / R8 added rows, not tasks; review 2 removed a backfill pass and added the Cutoff matrix, which replaced the cutoff wording of six tasks). Code blocks remain limited to what signatures and tests do not determine: the saga type surface, two proto messages, DDL fragments, the six `advance` rules, the `Advance` batching / error classes, and the transition tables. No function body is transcribed. The longest prose items (Task 5 `Advance`, Task 12 handler, Task 15 hooks, Task 17 kill model) are decision lists. Tasks 1 and 19 each contain exactly one step that needs the controller; everything else in them runs without a window. Task 15 is still the largest single task (hooks + approval + routes + their nginx rows); if a reviewer wants it smaller, the natural cut is hooks / approval (payments, orders) versus routes (commercehttp, nginx).
