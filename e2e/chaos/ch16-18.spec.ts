// Checkout chaos (GO-API-31), part of the opt-in `chaos` project (`pnpm e2e:chaos -g CH-1[678]`, against
// `pnpm full:up:scale`; e2e/chaos/README.md). Each case has its own ON_SALE event (e2e/checkout-fixtures.ts), the
// waiting room OFF, and ends with the inventory invariants (01 §8.3: I1–I4, I6) empty.
//   CH-16 one of the commerce replicas (2+) is SIGKILLed while order POSTs are in flight → every buyer's retry with
//         the same Idempotency-Key is answered by the surviving replica while the killed one is still down (the
//         edge fails over), with the same order as a first 201 (never a second one), one order per buyer; after the
//         killed replica is back, a replay is still the same order.
//   CH-17 an IPN storm: 200 concurrent signed mock IPNs for one attempt → PAID once, one `order.paid`, sold 1.
//   CH-18 Postgres restarts during a 50-buyer burst on 30 tickets → no oversell, one order per buyer at most,
//         invariants empty after recovery.
import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import { EDGE_URL, endLiveSessions, waitForEdgeState } from '../../apps/waiting-page/e2e/helpers.js';
import { BuyerApi, createSaleEvent, invariantViolations, mockIpnForm, postIpn, sqlValue, type ApiAnswer } from '../checkout-fixtures.js';
import { compose, containers, killContainer, PG_SERVICE, restoreStack, sleep, startContainer, waitHealthy } from './harness.js';

test.beforeAll(async () => {
  await restoreStack();
  await endLiveSessions();
  await waitForEdgeState('OFF');
});

test.afterEach(async () => {
  await restoreStack();
});

/**
 * Answers after which the buyer tries again: the ones that leave the intent open (apps/web intent.ts: no answer,
 * 5xx, 409 IDEMPOTENCY_IN_PROGRESS; same key) and the per-customer rate limit (429, after Retry-After; it is
 * checked before the idempotency lookup, so the same key is fine there too).
 */
const rateLimited = (a: ApiAnswer) => a.status === 429 && a.code === 'RATE_LIMITED';
const retriable = (a: ApiAnswer) => a.status === 0 || a.status >= 500 || (a.status === 409 && a.code === 'IDEMPOTENCY_IN_PROGRESS')
  || rateLimited(a);

/** POST /v1/me/orders with one key until a definitive answer (or `deadlineMs`). */
async function orderUntilAnswered(b: BuyerApi, body: unknown, key: string, deadlineMs: number, again: (a: ApiAnswer) => boolean = retriable): Promise<{ last: ApiAnswer<{ orderId: string; status: string }>; tries: number }> {
  let tries = 0;
  for (;;) {
    tries++;
    const last = await b.order(body, key);
    if (!again(last) || Date.now() > deadlineMs) return { last, tries };
    await sleep(last.retryAfter ? last.retryAfter * 1000 : 300 + Math.random() * 400);
  }
}

async function apiAnswers(): Promise<void> {
  await expect.poll(async () => {
    // commerce answers (the catalog routes are another service since Task 12): unauthenticated → 401
    const r = await fetch(`${EDGE_URL}/v1/me/orders/00000000-0000-4000-8000-000000000001`, { signal: AbortSignal.timeout(5_000) }).catch(() => null);
    return r?.status ?? 0;
  }, { timeout: 120_000, intervals: [1_000] }).toBe(401);
}

test('CH-16 a commerce replica killed between create and response: the other answers, same key → same order', async () => {
  test.setTimeout(5 * 60_000);
  const ev = await createSaleEvent({ ga: { capacity: 100 }, slugPrefix: 'ch16' });
  const replicas = (await containers('commerce')).filter((c) => c.status === 'running');
  expect(replicas.length, 'commerce runs 2+ replicas (pnpm full:up:scale)').toBeGreaterThanOrEqual(2);
  const killed = replicas[0]!;
  const body = { showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty: 1 }] };
  const buyers = await Promise.all(Array.from({ length: 12 }, () => BuyerApi.create()));
  const keys = buyers.map(() => randomUUID());

  // all POSTs in flight, staggered over ~120 ms, and one replica SIGKILLed in the middle of them: on it, some are
  // mid-transaction (rolled back), some committed but never answered; the rest went to the other replica
  const first = buyers.map((b, i) => sleep(i * 10).then(() => b.order(body, keys[i]!)));
  await sleep(60);
  await killContainer(killed);
  const firstAnswers = await Promise.all(first);

  // the surviving replica answers every retry while the killed one is still down
  const deadline = Date.now() + 120_000;
  const finals = await Promise.all(buyers.map((b, i) => orderUntilAnswered(b, body, keys[i]!, deadline)));
  expect((await containers('commerce')).find((c) => c.id === killed.id)?.status, 'the killed replica is still down').not.toBe('running');
  test.info().annotations.push({ type: 'first answers', description: JSON.stringify(firstAnswers.map((a) => a.status)) });
  for (const [i, f] of finals.entries()) {
    expect(f.last.status, `buyer ${i}: ${JSON.stringify(f.last.body)}`).toBe(201);
    if (firstAnswers[i]!.status === 201) expect(f.last.body.orderId).toBe(firstAnswers[i]!.body.orderId);
  }

  await startContainer(killed);
  await waitHealthy(killed);
  await apiAnswers();
  for (const [i, f] of finals.entries()) {
    // the same key again replays the same order, whichever replica answers. The retries above (409
    // IDEMPOTENCY_IN_PROGRESS for up to the 30 s lease of the killed request's key) may have spent this customer's
    // order bucket (07 §8.1, 10/min, checked before the idempotency lookup): only a 429 RATE_LIMITED is waited out
    // (Retry-After), like the client does; a 5xx, network error or IN_PROGRESS on the replay fails the test
    const again = await orderUntilAnswered(buyers[i]!, body, keys[i]!, Date.now() + 90_000, rateLimited);
    expect(again.last.status, `buyer ${i} replay: ${JSON.stringify(again.last.body)}`).toBe(201);
    expect(again.last.body.orderId).toBe(f.last.body.orderId);
  }
  // one order (and one hold) per buyer, nothing else
  expect(Number(await sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}'`))).toBe(buyers.length);
  expect(Number(await sqlValue(`SELECT count(DISTINCT customer_id) FROM commerce.orders WHERE show_id = '${ev.showId}'`))).toBe(buyers.length);
  expect(Number(await sqlValue(`SELECT held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`))).toBe(buyers.length);
  expect(await invariantViolations()).toEqual([]);
});

test('CH-17 IPN storm: 200 concurrent mock IPNs for one attempt → one PAID, one order.paid', async () => {
  const ev = await createSaleEvent({ ga: { capacity: 10 }, slugPrefix: 'ch17' });
  const b = await BuyerApi.create();
  const o = await b.order({ showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty: 1 }] }, randomUUID());
  expect(o.status, JSON.stringify(o.body)).toBe(201);
  const orderId = o.body.orderId;
  const p = await b.pay(orderId, 'MOCK');
  expect(p.status, JSON.stringify(p.body)).toBe(200);
  const form = await mockIpnForm(p.body.payUrl, 'pay');

  const statuses = await Promise.all(Array.from({ length: 200 }, () => postIpn(form)));
  const counts = statuses.reduce<Record<number, number>>((m, s) => ({ ...m, [s]: (m[s] ?? 0) + 1 }), {});
  test.info().annotations.push({ type: 'IPN answers', description: JSON.stringify(counts) });
  expect(statuses.filter((s) => s === 0 || s >= 500), JSON.stringify(counts)).toEqual([]);

  await expect.poll(async () => (await b.get(orderId)).body?.status, { timeout: 30_000 }).toBe('PAID');
  expect(await sqlValue(`SELECT count(*) FROM commerce.outbox WHERE type = 'order.paid' AND payload->>'orderId' = '${orderId}'`)).toBe('1');
  expect(await sqlValue(`SELECT count(*) FROM commerce.payment_attempt WHERE order_id = '${orderId}' AND status = 'SUCCEEDED'`)).toBe('1');
  expect(await sqlValue(`SELECT sold_count || '/' || held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe('1/0');
  expect(await sqlValue(`SELECT count(*) FROM commerce.refund WHERE order_id = '${orderId}'`)).toBe('0');
  expect(await invariantViolations()).toEqual([]);
});

test('CH-18 Postgres restarts during a 50-buyer burst: no oversell, invariants empty after recovery', async () => {
  test.setTimeout(6 * 60_000);
  const CAPACITY = 30;
  const ev = await createSaleEvent({ ga: { capacity: CAPACITY }, slugPrefix: 'ch18' });
  const [pg] = await containers(PG_SERVICE.commerce); // commerce's instance: orders, holds, inventory
  const body = { showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty: 1 }] };
  const buyers = await Promise.all(Array.from({ length: 50 }, () => BuyerApi.create()));
  const deadline = Date.now() + 180_000;
  const burst = buyers.map((b, i) => sleep(i * 20).then(() => orderUntilAnswered(b, body, randomUUID(), deadline)));
  await sleep(400);
  await compose(['restart', '-t', '5', PG_SERVICE.commerce], { timeoutMs: 120_000 });
  await waitHealthy(pg!);
  const finals = await Promise.all(burst);
  await apiAnswers();

  const by = finals.reduce<Record<string, number>>((m, f) => {
    const k = `${f.last.status} ${f.last.code ?? ''}`.trim();
    return { ...m, [k]: (m[k] ?? 0) + 1 };
  }, {});
  test.info().annotations.push({ type: 'final answers', description: JSON.stringify(by) });
  // every buyer got a definitive answer: an order or "sold out" (never a 500 left unanswered by a retry)
  for (const f of finals) {
    expect([201, 409], JSON.stringify(f.last)).toContain(f.last.status);
    if (f.last.status === 409) expect(['SOLD_OUT', 'INSUFFICIENT_QUANTITY']).toContain(f.last.code);
  }
  const ok = finals.filter((f) => f.last.status === 201).length;
  expect(ok).toBe(CAPACITY); // 50 buyers for 30 tickets: all 30 go, no more
  expect(Number(await sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}'`))).toBe(ok);
  expect(Number(await sqlValue(`SELECT count(DISTINCT customer_id) FROM commerce.orders WHERE show_id = '${ev.showId}'`))).toBe(ok);
  expect(await sqlValue(`SELECT held_count + sold_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe(String(CAPACITY));
  await expect.poll(() => invariantViolations(), { timeout: 30_000, intervals: [2_000] }).toEqual([]);
});
