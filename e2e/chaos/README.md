# Waiting-room chaos suite (Playwright project `chaos`)

End-to-end failure tests for the waiting room (spec 06 §7, §9) against the whole stack in containers.

```sh
pnpm full:up:scale      # the chaos suite needs replicas: docker-compose.yml + docker-compose.scale.yml
                        # (commerce ×3, queue-http ×2, queue-controller ×2; the rest ×1: pgbouncer, pg-commerce / pg-wrcat / pg-core, redis,
                        # kafka, identity, catalog, ticketing, notification, web on :8080; admin :3000; api facade :4020).
                        # Plain `pnpm full:up` is 1 replica per service and fails the replica asserts (CH-16, CH-20); CH-06 and CH-08 also only mean something with 2 queue replicas.
pnpm e2e:chaos          # needs the scale stack. E2E_CHAOS=1 E2E_COMPOSE_PROJECT=dticket-full E2E_COMPOSE_FILES=docker-compose.yml,docker-compose.scale.yml playwright test --project chaos
pnpm e2e:chaos -g CH-07 # one case
```

- Docker commands use `DOCKER_HOST` when set, else OrbStack's `~/.orbstack/run/docker.sock` when it exists.
- `CHAOS_BOTS` (default 300): HTTP bots per case. The session rate while the fault runs is `max(1, ⌊N/150⌋)`,
  so the bots ahead keep the browser buyer waiting for about 100 s; after the fault it goes to 40/s.
- The suite is opt-in: the `chaos` project exists only with `E2E_CHAOS=1`, so `pnpm e2e` never runs it.
- It ends every live session and creates its own. Do not run it against a stack you care about. Never run
  it together with `pnpm dev` (same host ports).
- Per-case summaries (invariants, HTTP counts, timeline) land in `test-results/chaos/<case>.json`.

## Harness (`harness.ts`)

- **Queue**: every case runs in the seed event's own waiting room (`QID` = the id of `dem-nhac-mua-ha`; the gate is
  switched on with `POST /admin/v1/waiting-room/events/{id}/on`, 503 `EVENT_STATE_PENDING` retried). Since GO-API-73 an
  event is gated only by its own room: a `main` session would send the browser buyer straight to the checkout.
- **Bots** (`Swarm`): N buyers minted with `POST /dev/token`, joined through the edge (`POST /wr/v1/join?q=<QID>`), one
  shared `/wr/v1/status?q=<QID>` poll per second, `GET /wr/v1/me` after a `gen` change (random 0–5 s delay),
  redeem once called (429 → `retryAfterMs`, `WR_TICKET_STALE` → the server's ticket, 503 → back-off),
  like `tools/loadtest/wr/common.js` `waitAndRedeem`. A bot whose entry is gone (`410 NO_ENTRY`) is
  marked lost and joins again, at the back.
- **Browser buyer** (`Buyer`): event page → "Mua vé" → `/login?next=` → `/dev/token` hand-off (`loginVia`) →
  "Vào hàng chờ" (asserted: it is on `/waiting` holding a ticket of the event's queue, never sent straight to checkout) → waits → auto-redeem → `/checkout/dem-nhac-mua-ha` → `POST /v1/me/orders`.
- **Faults**: `docker compose -p dticket-full …` (`stop`/`start`/`pause`/`unpause`), `docker kill -s KILL` /
  `docker restart` on one replica (compose has no per-replica index), `redis-cli` (`FLUSHALL`,
  `CONFIG SET maxmemory`), `context.setOffline`.
- **Teardown** (`restoreStack`, after every case, also on failure): unpause everything, `up -d --no-build
  --no-deps --wait` every service, `CONFIG SET maxmemory 0`, drop `wr:main:health`, wait for the edge and the
  api, end the session.

## Invariants (checked by `Chaos.finish()` after every case)

| # | Invariant | How |
|---|---|---|
| 1 | No lost place | every customer that got a seq has its `waiting_room_ticket` row with that seq (polled up to 45 s for the 1 s writer); then `HGET wr:<QID>:e:{cid} seq` equals PG |
| 2 | No duplicates | no seq twice in `waiting_room_ticket`, no customer twice in `waiting_room_admission` (session-scoped) |
| 3 | No HTTP 500 | every answer the bots and the browser saw; 503 and 429 are allowed, 502/504 only where the case says so |
| 4 | Same seq | the buyer's stored and shown seq do not change across the fault, and its admission JWT carries that seq |
| 5 | Checkout | the buyer is redirected to `/checkout/` by itself and the order POST answers 201 |
| 6 | Progress | 5 probes joined after the fault are called and admitted |

## Cases

CH-01…CH-15: the waiting room (`chaos.spec.ts`, invariants 1–6 above). CH-19, CH-20: events and the relay (`ch19-20.spec.ts`,
same per-case event and inventory invariants as CH-16…CH-18). CH-16…CH-18: the checkout (`ch16-18.spec.ts`, its own
ON_SALE event per case through the backoffice API, `e2e/checkout-fixtures.ts`; the waiting room OFF; the inventory
invariants of `backend/internal/inventory/invariants.sql` — the file the api embeds — instead of 1–6).

| ID | Scenario | Injected fault | Case-specific assertions (plus invariants 1–6) | Expected |
|---|---|---|---|---|
| CH-01 | Redis loses everything while users wait | `redis-cli FLUSHALL` | origin `/status` never says OFF; `gen` bumps; serving restored; `WR_RECOVERY` audit row | pass |
| CH-02 | Redis container restart | `compose stop redis`, 10 s, `start` | origin answers 503 while Redis is down | pass |
| CH-03 | Redis frozen | `compose pause redis` 10 s | origin `/status` 503; only 503 (no 500) in the window; probes joined after unpause | pass |
| CH-04 | Postgres down | `compose stop pg-wrcat` (the waiting room's instance) 30 s | 10 joins succeed during the outage; a redeem that passes valve 1 (the bots' redeems held, a 429 retried) answers 503 `WR_RECOVERING`; nobody is admitted while PG is down; every ticket in PG afterwards; an automatic hard pause is resumed by the test as the operator would | pass |
| CH-05 | One queue-http dies | `docker kill -s KILL` queue-http-1 | 20 joins after the kill succeed; serving advances; 502 allowed only for requests in flight (≤ 5 s after the kill); no request left unanswered (20 s client timeout) after that | pass (was bug B3; edge: 1 s connect timeout, next upstream, DNS re-resolve) |
| CH-06 | Every queue-http dies | SIGKILL both, ~25 s, `start` | page shows "Đang kết nối lại…" (`RECOVERING`) and keeps its seq; leaves RECOVERING after restart; 502 allowed | pass |
| CH-07 | Leader controller dies | SIGKILL the container named by `wr:<QID>:leader` | another id holds `wr:<QID>:leader` within 5 s; serving advances within 20 s | pass |
| CH-08 | Rolling restart | `docker restart -t 10` queue-http ×2, controller ×2, api, one at a time | invariants only | pass |
| CH-09 | Checkout (api) down | `compose stop api` | serving frozen while the api is down | pass (was gap B2; the api publishes its health, a silent api for 10 s brakes to 0) |
| CH-09b | Checkout down, brake fed by the test | `compose stop api`; the test posts `/internal/dev/health` from an api probe | brakeFactor → 0, serving frozen 15 s; after restart the brake releases (> 0) | pass |
| CH-10 | Browser offline while waiting | `context.setOffline(true)` 30 s | page shows "Đang kết nối lại…", same seq, back to WAITING online | pass |
| CH-11 | Browser offline while called | offline, rate → 40 until serving ≥ seq, +20 s | stays on /waiting offline; online → checkout | pass |
| CH-12 | Two tabs, one account | second tab logs in with the same customer | one tab on checkout (201), the other shows "Mở ở tab này", one order | pass |
| CH-13 | Redis out of memory | `CONFIG SET maxmemory <used − 256 KiB>` 15 s | only 503 (never 500) in the window; recovery after reset | pass (was bug B1: Redis OOM → 500 INTERNAL) |
| CH-14 | Double failure | SIGKILL queue-http-1 mid join burst (200), wait 2 reconcile periods (10 s), then `FLUSHALL` | invariant 1 | pass (the leader reconciles Redis → PG every 5 s; a Redis loss within one period of the kill can still lose the newest rows) |
| CH-16 | A commerce replica dies mid-order (GO-API-31; GO-API-92: several replicas; the scale stack runs three) | 12 `POST /v1/me/orders` in flight, `docker kill -s KILL` one of the commerce replicas | while the killed replica is still down, every buyer's retry with the same Idempotency-Key is answered 201 by the other one (the edge fails over), with the same orderId as a first 201 (or the one committed without an answer); after the restart a replay is the same order; one order + one hold per buyer; inventory invariants (01 §8.3) empty | pass |
| CH-17 | IPN storm | 200 concurrent signed mock IPNs (success) for one attempt | no 5xx; order PAID; one `order.paid` outbox row; one SUCCEEDED attempt; sold 1 / held 0; no refund; invariants empty | pass expected (not yet run) |
| CH-18 | Postgres restart in a buying burst | 50 buyers on 30 GA tickets, `compose restart pg-commerce` 0.4 s in | every buyer ends 201 or SOLD_OUT (retrying 5xx / no answer / IN_PROGRESS / 429 with its key); exactly 30 orders, one per buyer; held + sold = 30; invariants empty after recovery | pass expected (not yet run) |
| CH-19 | Kafka down during checkout (GO-API-92) | 4 buyers admitted through the event's gate, `compose stop kafka` for 60 s while they order and pay | orders 201 and PAID with Kafka down; `order.paid` pending in `commerce.outbox`, no ticket, no admission released meanwhile; after `start`: one ticket per order, notification saw each `tickets.issued` once, every admission `released_at` set and the gate's active count back to 0 | pass |
| CH-20 | Relay leader killed mid-batch (GO-API-92) | Kafka paused under the leader's batch of 12 paid orders, `docker kill -s KILL` the commerce replica holding `outbox.relay`, unpause | the other replica holds the lease; the checkout goes on through it; every order's events published, exactly one ticket per order (republished records deduped), invariants empty | pass |
| CH-15 | Large opening | `assign_open` Lua past the 3 s client read timeout | — | **fixme** (needs a ~10^5 pre-queue) |

Bugs B1–B3 and the CH-14 gap (evidence in `.superpowers/sdd/2026-11-18-go-api-web/chaos-report.md`) are
fixed (`chaos-fixes-report.md`); their cases are normal tests now. Only CH-15 stays `fixme`.
