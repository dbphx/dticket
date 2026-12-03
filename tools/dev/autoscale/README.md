# dev:autoscale: simulated buyers drive the HPAs of dev-hpa

`pnpm dev:autoscale` (run.sh) does one full pass against OrbStack's Kubernetes, with the compose data stack running:

1. `pnpm dev:k8s:up` (dev-hpa overlay), waits for the gateway ports.
2. `prep.mjs`: a fresh ON_SALE event (its own show, GA capacity 12000 by default, 8 inventory buckets) and a waiting-room
   session on the main queue, driven to ACTIVE (rate 300/s). It refuses to start when a live session of the main queue
   already exists (`AUTOSCALE_END_LIVE_SESSIONS=1` ends it); sessions of other queues are left alone.
3. k6 (`grafana/k6:0.54.0`, in a container, reaching the gateway through `host.orb.internal`) runs
   `tools/loadtest/journey/journey.js`: event page, dev token, join, poll `/status`, redeem, order, MOCK payment (signed
   IPN), `GET /v1/me/tickets`. Steps of 100 -> 1000 -> 3000 VU (180 s each), then 120 s down. Every iteration is a new buyer.
4. Every 10 s `hpa.csv` / `hpa.log` get the HPA replicas, desired replicas, CPU and `kubectl top pods`.
5. After k6 ends it waits (at most `SCALEDOWN_WAIT_S`, 600) for every HPA to be back at 1 pod.
6. `verify.mjs`: I1-I6 and the other checks of `backend/internal/inventory/invariants.sql` (whole database), M1-M3 scoped to
   the run's show (same queries as `e2e/scale/scale.spec.ts`), no order with two PAID transitions or two SUCCEEDED
   attempts, tickets in PAID orders = tickets issued = sold count, held 0 (it waits up to `SETTLE_S`, 240, for pending
   orders to finish or expire).
7. `pnpm dev:k8s:down` (`KEEP_UP=1` leaves the stack up). Compose is never touched. It writes to the dev database
   (thousands of orders and tickets per run; nothing is deleted).

Knobs (env): `VU1 VU2 VU3`, `STAGE_S`, `DOWN_S`, `CAPACITY`, `QTY`, `WR_RATE`, `SCALEDOWN_WAIT_S`, `SETTLE_S`, `KEEP_UP`.
Results: `tools/dev/autoscale/results/<timestamp>/` (git-ignored): `hpa.csv`, `hpa.log`, `k6.log`, `k6-summary.json`,
`verify.json`, `pods.json`, `run.json`.

Pass (`gate.mjs`, the last step of run.sh; the exit code of `pnpm dev:autoscale` is 0 only when all hold):
- commerce AND queue-http reached more than 1 pod, and every HPA is back at 1 pod within `SCALEDOWN_WAIT_S` of the end of k6;
- 0 invariant violations (I1-I6, M1-M3, no order PAID twice or with two SUCCEEDED attempts);
- sold count = capacity = tickets in PAID orders = issued tickets, held 0, no order left PENDING_PAYMENT;
- k6 exit code 0 (thresholds `journey_5xx` < 1 % of requests and `journey_failed` < 0.1 % of journeys: a journey fails on any
  unexpected answer, including a failed join; the event page, the order-status poll and `GET /v1/me/tickets` must answer 200,
  and the tickets list must hold the bought tickets).

The recorded pass: `VU3=2000 CAPACITY=8000 pnpm dev:autoscale` (the defaults are 3000 VU and capacity 12000, which this laptop does not sustain).

## Results (2026-12-03, laptop shared with the compose stack)

| | run 1: 100/1000/3000 VU | run 2: 100/1000/2000 VU (recorded pass) |
|---|---|---|
| max pods | web 3, queue-http 4, commerce 3, identity 2, catalog 2, ticketing 2, notification 1 | web 3, queue-http 2, commerce 2, identity 2, catalog 2, ticketing 2, notification 1 |
| all HPAs back to 1 pod | 74 s after k6 end | 118 s after k6 end |
| k6 | 246k requests, p95 5.6 s, 14.7 % 5xx | 219k requests, p95 1.2 s, 0.55 % 5xx (counted without the waiting room's designed 503s) |
| tickets sold / capacity | 7656 / 12000 (2054 still held by 1027 pending orders, no demand left) | 8000 / 8000, 4000 PAID orders, 8000 issued, held 0 |
| invariant violations | 0 | 0 |
| `commerce.orders` | 2050 -> 6906 | 6906 -> 10906 |

**3000 VU is more than this laptop sustains.** At about 3000 VU the shared Postgres ran out of connection slots (max 100;
the pods' `catalog` sale-lock connection goes straight to Postgres, a newly scaled catalog pod crash-looped with
"remaining connection slots are reserved"), commerce got `context deadline exceeded` on PgBouncer (default_pool_size 20 is
shared with compose) and `POST /v1/me/orders` answered 500 in bursts. The data stayed correct (0 violations, every paid
order has its tickets), but buyers were lost, so the sold count did not reach capacity. The recorded pass is therefore capped
at 2000 VU. Fixed since (GO-API-122): PgBouncer's real connections are capped per role (sum 95, `max_db_connections` 100)
under the compose Postgres `max_connections=200`, a client queued over 10 s fails fast (`query_wait_timeout`), and overload
or failover errors answer 503 + `Retry-After` instead of 500 (docs/system/operations.md, "Kết nối Postgres"). Rerun of the
pass profile after that fix (`VU3=2000 CAPACITY=8000`): GATE PASSED, 222.9k requests, p95 503 ms, 5xx 0.06 %, 0 unexpected
of 26060 journeys, 8000 / 8000 sold = paid = issued, 0 violations, max pods commerce 3 / web 3 / others 2. On staging (real pooler sizes) rerun with `VU3=3000`. Evidence of the 3000 VU run (`results/` is git-ignored, so the excerpts are kept here):

```
pg_stat_activity during the burst (max_connections 100, superuser_reserved 3), connections per role:
  svc_waitingroom 20, svc_ticketing 20, svc_commerce 20, svc_catalog 16, svc_identity 14, svc_notification 5, (none) 5, dticket 2
catalog pod that scaled out (CrashLoopBackOff, restart 2):
  ERROR catalog failed: postgres (sale locks): ping pg: failed to connect to `user=svc_catalog database=dticket`:
  ... server error: FATAL: remaining connection slots are reserved for ...
commerce (one pod, 3 min window):
  26x ERROR orders: request failed: context deadline exceeded   (+ 7x "timeout: context deadline exceeded")
  WARN readiness check failed check=postgres: context deadline exceeded
k6 (07:47:26Z onwards, dozens per second for a few seconds):
  POST /v1/me/orders -> 500 {"error":{"code":"INTERNAL",...}}
  POST /wr/v1/redeem -> 503 WR_PAUSED (the waiting room's auto-brake, by design)
```

HPA timeline of run 2 (replicas, one row per minute of the log; k6 starts in minute 3): web 1 -> 2 (min 4) -> 3 (min 6) -> 2
(min 11) -> 1 (min 12); commerce 1 -> 2 (min 4) with 1-2 afterwards; queue-http 1 -> 2 (min 7) -> 1 (min 11);
identity and catalog 2 at the 2000 VU step. The HPA flaps between 1 and 2 on commerce/ticketing at the end of a step
(60 s scale-down window).

The dev `/dev/token` answered 500 now and then ("duplicate key value violates unique constraint customer_phone_key": two random
customers derived the same phone); the journey counts it as `unexpected` and moves on.
