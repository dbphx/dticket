// Scale suite (GO-API-117), part of the opt-in `scale` project (`pnpm e2e:scale`, against `pnpm full:up:scale`:
// commerce x3, queue-http x2, queue-controller x2; e2e/scale/README.md). Every test has its own ON_SALE event
// (no waiting-room gate) and ends with the inventory invariants I1-I6 and the money invariants M1-M3 empty.
// The asserted outcomes are the constraints of docs/system/idempotency.md (M1, M3, M4, M7, M8).
//   1 oversell        200 buyers race for 50 seats through the gateway -> exactly 50 PAID, sold_count 50
//   2 duplicate IPN   one success IPN sent 20 times at once -> one PAID transition, one order.paid, one ticket set
//   3 duplicate create the same Idempotency-Key 10 times at once -> one order, every answer the same orderId
//   4 replica killed  30 payments, then 30 refunds (show cancelled), a commerce replica SIGKILLed in each phase ->
//                     <= 1 PAID per order, <= 1 refund per (attempt, kind), every refund SUCCEEDED, M1-M3 empty
import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import { BuyerApi, admin, createSaleEvent, invariantViolations, mockIpnForm, postIpn, sqlValue, type ApiAnswer, type SaleEvent } from '../checkout-fixtures.js';
import { psql, containers, killContainer, restoreStack, sleep } from '../chaos/harness.js';

/** M1-M3 of backend/internal/payments/apply.go (moneyInvariants), restricted to one show's orders. */
function moneyViolationsSql(showId: string): string {
  const s = `'${showId}'`;
  return `
SELECT 'M1 paid order without its SUCCEEDED attempt: ' || o.id FROM commerce.orders o
  WHERE o.show_id = ${s} AND o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED','REFUNDED')
    AND NOT EXISTS (SELECT 1 FROM commerce.payment_attempt a WHERE a.id = o.paid_attempt_id AND a.status = 'SUCCEEDED')
UNION ALL
SELECT 'M2 extra SUCCEEDED attempt without a refund: ' || a.id FROM commerce.payment_attempt a JOIN commerce.orders o ON o.id = a.order_id
  WHERE o.show_id = ${s} AND a.status = 'SUCCEEDED' AND a.id IS DISTINCT FROM o.paid_attempt_id
    AND NOT EXISTS (SELECT 1 FROM commerce.refund r WHERE r.payment_attempt_id = a.id)
UNION ALL
SELECT 'M3 money without ticket: ' || a.id FROM commerce.payment_attempt a JOIN commerce.orders o ON o.id = a.order_id
  WHERE o.show_id = ${s} AND a.status = 'SUCCEEDED' AND o.status IN ('PENDING_PAYMENT','EXPIRED','CANCELLED')
    AND NOT EXISTS (SELECT 1 FROM commerce.refund r WHERE r.payment_attempt_id = a.id AND r.status <> 'REJECTED')`;
}

async function moneyViolations(showId: string): Promise<string[]> {
  return (await psql(moneyViolationsSql(showId))).map((r) => r.join('|'));
}

const TERMINAL_BAD = new Set([400, 401, 403, 404, 422]);
const retriable = (a: ApiAnswer) => a.status === 0 || a.status >= 500
  || (a.status === 409 && a.code === 'IDEMPOTENCY_IN_PROGRESS') || (a.status === 429 && a.code === 'RATE_LIMITED');

/** Repeats `fn` with the same input (so the same Idempotency-Key) until a definitive answer or the deadline. */
async function untilAnswered<T>(fn: () => Promise<ApiAnswer<T>>, deadlineMs: number): Promise<ApiAnswer<T>> {
  for (;;) {
    const a = await fn();
    if (!retriable(a) || Date.now() > deadlineMs) return a;
    await sleep(a.retryAfter ? a.retryAfter * 1000 : 300 + Math.random() * 400);
  }
}

/** Pays one order with the mock gateway: attempt, then the signed success IPN (re-sent until the edge answers 200). */
async function payAndNotify(b: BuyerApi, orderId: string, deadlineMs: number): Promise<void> {
  const key = randomUUID();
  const p = await untilAnswered(() => b.pay(orderId, 'MOCK', key), deadlineMs);
  if (p.status !== 200) throw new Error(`pay ${orderId} → ${p.status} ${JSON.stringify(p.body)}`);
  for (;;) {
    let status = 0;
    try { status = await postIpn(await mockIpnForm(p.body.payUrl, 'pay')); } catch { /* replica down: try again */ }
    if (status === 200) return;
    if (Date.now() > deadlineMs) throw new Error(`IPN of ${orderId} never answered 200 (last ${status})`);
    await sleep(300 + Math.random() * 400);
  }
}

const orderBody = (ev: SaleEvent, qty = 1) => ({ showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty }] });

/** Waits until the stack answers like a fresh `full:up`: the edge, commerce (401 unauthenticated) and the catalog. */
async function stackReady(): Promise<void> {
  await expect.poll(async () => {
    const r = await Promise.all([
      fetch('http://localhost:8080/v1/me/orders/00000000-0000-4000-8000-000000000001', { signal: AbortSignal.timeout(5_000) }).then((x) => x.status).catch(() => 0),
      fetch('http://localhost:8080/v1/events?status=on_sale', { signal: AbortSignal.timeout(5_000) }).then((x) => x.status).catch(() => 0),
    ]);
    return r.join(',');
  }, { timeout: 120_000, intervals: [1_000] }).toBe('401,200');
}

test.beforeAll(async () => {
  await restoreStack();
  await stackReady();
  const replicas = (await containers('commerce')).filter((c) => c.status === 'running');
  expect(replicas.length, 'commerce runs 3 replicas (pnpm full:up:scale)').toBe(3);
});

test.afterEach(async () => {
  await restoreStack();
});

test('oversell: 200 buyers race for 50 seats', async () => {
  test.setTimeout(8 * 60_000);
  const SEATS = 50;
  const BUYERS = 200;
  const ev = await createSaleEvent({ ga: { capacity: SEATS, maxPerOrder: 1 }, slugPrefix: 'scale-oversell' });
  const before = await sqlValue(`SELECT count(*) FROM commerce.orders`);
  const buyers = await Promise.all(Array.from({ length: BUYERS }, () => BuyerApi.create()));
  const deadline = Date.now() + 5 * 60_000;

  // all 200 order POSTs at once, one key each (a 5xx / 429 is retried with the same key, like the client does)
  const answers = await Promise.all(buyers.map((b) => { const key = randomUUID(); return untilAnswered(() => b.order(orderBody(ev), key), deadline); }));
  const by = answers.reduce<Record<string, number>>((m, a) => { const k = `${a.status} ${a.code ?? ''}`.trim(); return { ...m, [k]: (m[k] ?? 0) + 1 }; }, {});
  test.info().annotations.push({ type: 'order answers', description: JSON.stringify(by) });
  const won = answers.flatMap((a, i) => (a.status === 201 ? [{ b: buyers[i]!, orderId: a.body.orderId }] : []));
  for (const a of answers.filter((x) => x.status !== 201)) {
    expect(a.status, JSON.stringify(a)).toBe(409);
    expect(['SOLD_OUT', 'INSUFFICIENT_QUANTITY']).toContain(a.code);
  }
  expect(won.length, JSON.stringify(by)).toBe(SEATS);

  await Promise.all(won.map((w) => payAndNotify(w.b, w.orderId, deadline)));
  await expect.poll(() => sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}' AND status = 'PAID'`), { timeout: 60_000 }).toBe(String(SEATS));

  expect(await sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}'`)).toBe(String(SEATS));
  expect(await sqlValue(`SELECT sold_count || '/' || held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe(`${SEATS}/0`);
  test.info().annotations.push({ type: 'commerce.orders before/after', description: `${before} -> ${await sqlValue('SELECT count(*) FROM commerce.orders')}` });
  expect(await invariantViolations()).toEqual([]);
  expect(await moneyViolations(ev.showId)).toEqual([]);
});

test('duplicate IPN: one success sent 20 times at once', async () => {
  const ev = await createSaleEvent({ ga: { capacity: 10 }, slugPrefix: 'scale-ipn' });
  const b = await BuyerApi.create();
  const o = await b.order(orderBody(ev, 2), randomUUID());
  expect(o.status, JSON.stringify(o.body)).toBe(201);
  const orderId = o.body.orderId;
  const p = await b.pay(orderId, 'MOCK');
  expect(p.status, JSON.stringify(p.body)).toBe(200);
  const form = await mockIpnForm(p.body.payUrl, 'pay');

  // the gateway spreads the 20 POSTs over the three replicas
  const statuses = await Promise.all(Array.from({ length: 20 }, () => postIpn(form)));
  const counts = statuses.reduce<Record<number, number>>((m, s) => ({ ...m, [s]: (m[s] ?? 0) + 1 }), {});
  test.info().annotations.push({ type: 'IPN answers', description: JSON.stringify(counts) });
  expect(statuses.filter((s) => s !== 200), JSON.stringify(counts)).toEqual([]);

  await expect.poll(async () => (await b.get(orderId)).body?.status, { timeout: 30_000 }).toBe('PAID');
  // M4: one PAID transition in the history, one order.paid, one SUCCEEDED attempt, nothing refunded
  expect(await sqlValue(`SELECT count(*) FROM commerce.order_status_history WHERE order_id = '${orderId}' AND to_status = 'PAID'`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.outbox WHERE type = 'order.paid' AND payload->>'orderId' = '${orderId}'`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.payment_attempt WHERE order_id = '${orderId}' AND status = 'SUCCEEDED'`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.refund WHERE order_id = '${orderId}'`)).toBe('0');
  expect(await sqlValue(`SELECT sold_count || '/' || held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe('2/0');
  // tickets are issued by ticketing from order.paid (Kafka): one live ticket per order item, one set in all
  const items = await sqlValue(`SELECT count(*) FROM commerce.order_item WHERE order_id = '${orderId}'`);
  await expect.poll(() => sqlValue(`SELECT count(*) FROM ticketing.ticket WHERE order_id = '${orderId}'`), { timeout: 60_000 }).toBe(items);
  await sleep(3_000); // a duplicate issue would land shortly after the first
  expect(await sqlValue(`SELECT count(*) FROM ticketing.ticket WHERE order_id = '${orderId}'`)).toBe(items);
  expect(await sqlValue(`SELECT coalesce(max(n), 0) FROM (SELECT count(*) n FROM ticketing.ticket WHERE order_id = '${orderId}' AND status IN ('VALID','CHECKED_IN') GROUP BY order_item_id) t`)).toBe('1');
  expect(await invariantViolations()).toEqual([]);
  expect(await moneyViolations(ev.showId)).toEqual([]);
});

test('duplicate create: same Idempotency-Key 10 times at once', async () => {
  const ev = await createSaleEvent({ ga: { capacity: 10 }, slugPrefix: 'scale-create' });
  const b = await BuyerApi.create();
  const key = randomUUID();
  const body = orderBody(ev);
  const answers = await Promise.all(Array.from({ length: 10 }, () => b.order(body, key)));
  const by = answers.reduce<Record<string, number>>((m, a) => { const k = `${a.status} ${a.code ?? ''}`.trim(); return { ...m, [k]: (m[k] ?? 0) + 1 }; }, {});
  test.info().annotations.push({ type: 'create answers', description: JSON.stringify(by) });
  // every answer is the one order or "in progress" (the loser of the lease); never another 2xx order, never a 5xx
  for (const a of answers) {
    expect([201, 409], JSON.stringify(a)).toContain(a.status);
    if (a.status === 409) expect(a.code).toBe('IDEMPOTENCY_IN_PROGRESS');
  }
  const created = answers.filter((a) => a.status === 201);
  expect(created.length).toBeGreaterThanOrEqual(1);
  const ids = new Set(created.map((a) => a.body.orderId));
  expect([...ids], JSON.stringify(by)).toHaveLength(1);
  // the in-progress ones, retried with the same key, get the same order
  const retried = await Promise.all(answers.filter((a) => a.status === 409).map(() => untilAnswered(() => b.order(body, key), Date.now() + 60_000)));
  for (const a of retried) { expect(a.status, JSON.stringify(a)).toBe(201); expect(a.body.orderId).toBe([...ids][0]); }

  expect(await sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}'`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.hold h JOIN commerce.orders o ON o.id = h.order_id WHERE o.show_id = '${ev.showId}'`)).toBe('1');
  expect(await sqlValue(`SELECT held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe('1');
  expect(await invariantViolations()).toEqual([]);
});

test('replica killed mid-flow: 30 payments and 30 refunds, no double PAID or refund', async () => {
  // NOTE: the mock gateway keeps its state in each replica's memory, so "the gateway was called twice" cannot be
  // observed in dev; this test checks the DB side only (history, refund_auto_uq, refund status, M1-M3). The mock's
  // "mock refund call" log line (refundRef) is there for a manual count: docker logs <commerce> | grep -c.
  test.setTimeout(10 * 60_000);
  const N = 30;
  const ev = await createSaleEvent({ ga: { capacity: N, maxPerOrder: 1 }, slugPrefix: 'scale-kill' });
  const buyers = await Promise.all(Array.from({ length: N }, () => BuyerApi.create()));
  const deadline = Date.now() + 8 * 60_000;
  const orders = await Promise.all(buyers.map(async (b) => {
    const a = await untilAnswered(() => b.order(orderBody(ev), randomUUID()), deadline);
    expect(a.status, JSON.stringify(a)).toBe(201);
    return a.body.orderId;
  }));
  const before = await sqlValue(`SELECT count(*) FROM commerce.orders`);

  // phase 1: 30 payments in flight, one commerce replica SIGKILLed in the middle of them
  const running = (await containers('commerce')).filter((c) => c.status === 'running');
  const pay = Promise.all(buyers.map((b, i) => sleep(i * 15).then(() => payAndNotify(b, orders[i]!, deadline))));
  await sleep(150);
  await killContainer(running[0]!);
  await pay;
  await expect.poll(() => sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}' AND status = 'PAID'`), { timeout: 120_000 }).toBe(String(N));
  await restoreStack();
  await stackReady();

  // phase 2: the show is cancelled (SALE_CANCELLED refunds for all 30), another replica killed while they run
  const victim = (await containers('commerce')).filter((c) => c.status === 'running')[1]!;
  const cancel = untilCancelled(ev.showId, deadline);
  await sleep(200);
  await killContainer(victim);
  await cancel;
  await expect.poll(() => sqlValue(`SELECT count(*) FROM commerce.refund WHERE order_id IN (SELECT id FROM commerce.orders WHERE show_id = '${ev.showId}') AND status = 'SUCCEEDED'`),
    { timeout: 5 * 60_000, intervals: [2_000] }).toBe(String(N));
  await restoreStack();
  await stackReady();
  await sleep(5_000); // a late duplicate would land after the first

  const orderIds = `SELECT id FROM commerce.orders WHERE show_id = '${ev.showId}'`;
  expect(await sqlValue(`SELECT coalesce(max(n), 0) FROM (SELECT count(*) n FROM commerce.order_status_history WHERE to_status = 'PAID' AND order_id IN (${orderIds}) GROUP BY order_id) t`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.order_status_history WHERE to_status = 'PAID' AND order_id IN (${orderIds})`)).toBe(String(N));
  expect(await sqlValue(`SELECT coalesce(max(n), 0) FROM (SELECT count(*) n FROM commerce.refund WHERE order_id IN (${orderIds}) GROUP BY payment_attempt_id, kind) t`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.refund WHERE order_id IN (${orderIds})`)).toBe(String(N));
  expect(await sqlValue(`SELECT count(*) FROM commerce.refund WHERE order_id IN (${orderIds}) AND status <> 'SUCCEEDED'`)).toBe('0');
  expect(await sqlValue(`SELECT count(*) FROM commerce.outbox WHERE type = 'order.paid' AND (payload->>'orderId')::uuid IN (${orderIds})`)).toBe(String(N));
  test.info().annotations.push({ type: 'commerce.orders before/after', description: `${before} -> ${await sqlValue('SELECT count(*) FROM commerce.orders')}` });
  expect(await invariantViolations()).toEqual([]);
  expect(await moneyViolations(ev.showId)).toEqual([]);
});

/** Cancels the show through the backoffice (catalog -> commerce gRPC); the command is idempotent, so a failed call is repeated. */
async function untilCancelled(showId: string, deadlineMs: number): Promise<void> {
  for (;;) {
    try { await admin('POST', `/v1/admin/shows/${showId}/cancel`, { reason: 'scale e2e' }); return; } catch (e) {
      if (Date.now() > deadlineMs || TERMINAL_BAD.has(Number(/→ (\d+)/.exec((e as Error).message)?.[1]))) throw e;
      await sleep(500);
    }
  }
}
