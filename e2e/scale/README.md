# Scale suite (Playwright project `scale`)

Invariants of the commerce write paths with several replicas behind the gateway (docs/system/idempotency.md).

```sh
pnpm full:up:scale   # commerce x3, queue-http x2, queue-controller x2 (docker-compose.scale.yml)
pnpm e2e:scale       # E2E_SCALE=1 E2E_COMPOSE_PROJECT=dticket-full E2E_COMPOSE_FILES=docker-compose.yml,docker-compose.scale.yml
pnpm full:up         # back to one replica per service
```

| Test | Asserts |
|---|---|
| oversell: 200 buyers race for 50 seats | exactly 50 orders created and PAID, `sold_count` 50, I1-I6 and M1-M3 empty |
| duplicate IPN: one success sent 20 times at once | one `PAID` row in `order_status_history`, one `order.paid` outbox row, one SUCCEEDED attempt, one live ticket per order item |
| duplicate create: same Idempotency-Key 10 times at once | one order and one hold; every 201 carries the same `orderId` |
| replica killed mid-flow | 30 payments then 30 SALE_CANCELLED refunds with a commerce replica SIGKILLed in each phase: one PAID per order, one refund per `(payment_attempt_id, kind)`, all refunds SUCCEEDED, M1-M3 empty |

- Each test creates its own event (`createSaleEvent`), with no waiting-room gate. The suite is opt-in and never part of `pnpm e2e`.
- M1-M3 live only in Go (`payments.moneyInvariants`); `scale.spec.ts` repeats those queries, restricted to the test's show.
- The mock gateway keeps its state in each replica's memory, so "the gateway was called twice" is not observable in
  dev; the tests check the database only. The mock logs `mock refund call refundRef=...` (INFO) for each refund call,
  for a manual count: `docker logs <commerce container> 2>&1 | grep -c 'mock refund call'`.
- Run it after a fresh `full:up` only once catalog publish answers (the first minutes can 503 while catalog -> commerce gRPC warms up).
- `restoreStack` (the chaos harness teardown, run before the suite and after every test) also runs `CONFIG SET maxmemory 0`
  and `DEL wr:main:health` on the stack's Redis (it never flushes it).
- The kills of the last test are gated on DB state (PAID strictly between 1 and N-1; refunds created and not all
  SUCCEEDED) and the test fails if that window is missed. Tests 2 and 3 prove the spread by counting each commerce
  replica's "request" log lines for the IPN / order-create path.
- Killing the replica that runs `orders.cancel_show` (one job per show, 5 min lease) delays the refunds it had not
  created yet until the lease expires, so the refund settle wait is up to 8 min; that is the designed recovery, not a hang.
