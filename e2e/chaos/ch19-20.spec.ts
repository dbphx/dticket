// Events chaos (plan services-split Task 15), part of the opt-in `chaos` project (`pnpm e2e:chaos -g CH-19|CH-20`,
// against `pnpm full:up:scale`; e2e/chaos/README.md). Each case has its own ON_SALE event (e2e/checkout-fixtures.ts) and
// ends with the inventory invariants empty.
//   CH-19 Kafka is stopped for 60 s while admitted buyers order and pay: the checkout keeps working (nothing on the
//         buy path waits for Kafka), the paid orders' events wait in commerce.outbox, and once Kafka is back every
//         paid order gets its ticket exactly once (and notification its tickets.issued) and the waiting room releases every admission (the
//         waitingroom.orders consumer resumes).
//   CH-20 The commerce replica that leads the outbox relay is SIGKILLed with a batch in flight (Kafka frozen
//         under it, so the batch is produced but never marked): the other replica takes the lease and republishes;
//         no event is lost and no ticket is issued twice (the consumers dedupe the republished records).
import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import { endLiveSessions, liveStats, openGate, waitForEdgeState } from '../../apps/waiting-page/e2e/helpers.js';
import { BuyerApi, createSaleEvent, invariantViolations, mockIpnForm, postIpn, sqlValue, type SaleEvent } from '../checkout-fixtures.js';
import { compose, containers, docker, killContainer, psql, restoreStack, sleep, waitHealthy, type ContainerInfo } from './harness.js';

test.beforeAll(async () => {
  await restoreStack();
  await endLiveSessions();
  await waitForEdgeState('OFF');
});

test.afterEach(async () => {
  await restoreStack();
});

/** Joins the event's queue through the edge and redeems until admitted; returns the admission JWT. */
async function admitted(b: BuyerApi, eventId: string): Promise<string> {
  const j = await b.call<{ ticket: unknown }>('POST', `/wr/v1/join?q=${eventId}`, { turnstileToken: 'pass' });
  expect(j.status, `join ${JSON.stringify(j.body)}`).toBe(200);
  let ticket = j.body.ticket;
  // up to 3 min: a fault of an earlier case can leave the brake at 0 for its 60 s recovery window (global api health)
  const until = Date.now() + 3 * 60_000;
  for (;;) {
    const r = await b.call<{ admission?: string; error?: { details?: { ticket?: unknown; retryAfterMs?: number } } }>(
      'POST', `/wr/v1/redeem?q=${eventId}`, { ticket, turnstileToken: 'pass' });
    if (r.status === 200 && r.body.admission) return r.body.admission;
    if (r.code === 'WR_TICKET_STALE') ticket = r.body.error?.details?.ticket;
    else if (r.code !== 'WR_NOT_YET' && r.code !== 'WR_BUSY') throw new Error(`redeem → ${r.status} ${JSON.stringify(r.body)}`);
    if (Date.now() > until) throw new Error(`not admitted in time: ${r.status} ${r.code}`);
    await sleep(r.code === 'WR_BUSY' ? Math.min(2_000, Number(r.body.error?.details?.retryAfterMs ?? 500)) : 300);
  }
}

/** One GA ticket of `ev` ordered (201) and paid through the mock gateway's signed IPN; returns the order id. */
async function buyAndPay(b: BuyerApi, ev: SaleEvent, admission?: string): Promise<string> {
  const body = { showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty: 1 }] };
  const o = await b.call<{ orderId: string }>('POST', '/v1/me/orders', body,
    { 'idempotency-key': randomUUID(), ...(admission ? { 'x-admission-token': admission } : {}) });
  expect(o.status, `order ${JSON.stringify(o.body)}`).toBe(201);
  const p = await b.pay(o.body.orderId, 'MOCK');
  expect(p.status, `pay ${JSON.stringify(p.body)}`).toBe(200);
  expect(await postIpn(await mockIpnForm(p.body.payUrl, 'pay'))).toBe(200);
  await expect.poll(async () => (await b.get(o.body.orderId)).body?.status, { timeout: 30_000 }).toBe('PAID');
  return o.body.orderId;
}

const inList = (ids: string[]) => ids.map((id) => `'${id}'`).join(',');

/** Every paid order has exactly one ticket, notification saw it once, and the show has no other ticket. */
async function ticketsExactlyOnce(ev: SaleEvent, orderIds: string[], timeoutMs: number): Promise<void> {
  await expect.poll(async () => Number(await sqlValue(`SELECT count(DISTINCT order_id) FROM ticketing.ticket WHERE order_id IN (${inList(orderIds)})`, 'ticketing')),
    { timeout: timeoutMs, intervals: [1_000] }).toBe(orderIds.length);
  expect(Number(await sqlValue(`SELECT count(*) FROM ticketing.ticket WHERE show_id = '${ev.showId}'`, 'ticketing')), 'one ticket per order (qty 1), no duplicate')
    .toBe(orderIds.length);
  // the notification consumer saw each tickets.issued once (its inbox; the /dev/token buyers have no e-mail address,
  // so no email_message row is written for them). Two databases: the tickets.issued ids from ticketing's outbox,
  // then notification's inbox rows of those ids.
  await expect.poll(async () => {
    const issued = (await psql(`SELECT id FROM ticketing.outbox WHERE type = 'tickets.issued' AND key IN (${inList(orderIds)})`, 'ticketing')).map((r) => r[0]!);
    if (issued.length === 0) return 0;
    return Number(await sqlValue(`SELECT count(*) FROM notification.inbox WHERE event_id IN (${inList(issued)})`, 'notification'));
  }, { timeout: timeoutMs, intervals: [1_000] }).toBe(orderIds.length);
  expect(await sqlValue(`SELECT count(*) FROM commerce.outbox WHERE published_at IS NULL AND key IN (${inList(orderIds)})`)).toBe('0');
}

/**
 * openGate, retried while the waiting room's projection of the event still says DRAFT: the gate switch judges the
 * event by waitingroom.event_state, which trails the publish by the relay and consumer lag (409 EVENT_NOT_SELLABLE).
 */
async function openGateWhenSellable(eventId: string): Promise<Awaited<ReturnType<typeof openGate>>> {
  const until = Date.now() + 30_000;
  for (;;) {
    try {
      return await openGate(eventId, { maxActive: 50 });
    } catch (e) {
      if (Date.now() > until || !/→ 409 .*EVENT_NOT_SELLABLE/.test(String(e))) throw e;
      await sleep(500);
    }
  }
}

test('CH-19 Kafka stopped 60 s during checkout: no lost tickets, the waiting room releases after it returns', async () => {
  test.setTimeout(8 * 60_000);
  const N = 4;
  const ev = await createSaleEvent({ ga: { capacity: 20 }, slugPrefix: 'ch19' });
  const gate = await openGateWhenSellable(ev.eventId);
  const buyers = await Promise.all(Array.from({ length: N }, () => BuyerApi.create()));
  const admissions = await Promise.all(buyers.map((b) => admitted(b, ev.eventId)));
  await expect.poll(async () => (await liveStats(gate.id)).activeAdmissions, { timeout: 15_000 }).toBe(N);
  const [kafka] = await containers('kafka');
  expect(kafka, 'the kafka container').toBeTruthy();

  const stoppedAt = Date.now();
  await compose(['stop', '-t', '10', 'kafka'], { timeoutMs: 60_000 });
  // the checkout while Kafka is down: holds, payments and the IPN are commerce + Postgres + Redis only
  const orderIds = await Promise.all(buyers.map((b, i) => buyAndPay(b, ev, admissions[i])));
  // their events wait in the outbox; the waiting room has not seen order.paid, so every admission is still held
  expect(Number(await sqlValue(`SELECT count(*) FROM commerce.outbox WHERE type = 'order.paid' AND published_at IS NULL AND key IN (${inList(orderIds)})`)))
    .toBe(N);
  expect(Number(await sqlValue(`SELECT count(*) FROM ticketing.ticket WHERE show_id = '${ev.showId}'`, 'ticketing'))).toBe(0);
  expect((await liveStats(gate.id)).activeAdmissions, 'no release without Kafka').toBe(N);
  const left = 60_000 - (Date.now() - stoppedAt);
  if (left > 0) await sleep(left);
  expect(Number(await sqlValue(`SELECT count(*) FROM waitingroom.waiting_room_admission WHERE session_id = '${gate.id}' AND released_at IS NOT NULL`, 'waitingroom')))
    .toBe(0);

  await compose(['start', 'kafka'], { timeoutMs: 60_000 });
  await waitHealthy(kafka!, 120_000);
  // relays drain, ticketing issues, notification mails, the waiting room releases (waitingroom.orders)
  await ticketsExactlyOnce(ev, orderIds, 180_000);
  await expect.poll(async () => Number(await sqlValue(
    `SELECT count(*) FROM waitingroom.waiting_room_admission WHERE session_id = '${gate.id}' AND released_at IS NOT NULL`, 'waitingroom')),
  { timeout: 120_000, intervals: [1_000] }).toBe(N);
  await expect.poll(async () => (await liveStats(gate.id)).activeAdmissions, { timeout: 30_000 }).toBe(0);
  expect(await sqlValue(`SELECT sold_count || '/' || held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe(`${N}/0`);
  expect(await invariantViolations()).toEqual([]);
});

/** The commerce replica holding the outbox relay's lease (holder = `${hostname}-${pid}-${hex}`). */
async function relayLeader(): Promise<{ holder: string; container: ContainerInfo | null }> {
  const rows = await psql(`SELECT holder FROM commerce.periodic_lease WHERE name = 'outbox.relay' AND until > now()`);
  const holder = rows[0]?.[0] ?? '';
  const host = holder.split('-')[0] ?? '';
  return { holder, container: (await containers('commerce')).find((c) => host && c.hostname === host) ?? null };
}

test('CH-20 relay leader killed mid-batch: the other replica republishes, no lost or duplicated ticket', async () => {
  test.setTimeout(8 * 60_000);
  const N = 12;
  const replicas = await containers('commerce');
  expect(replicas.filter((c) => c.status === 'running').length, 'commerce runs 2+ replicas (pnpm full:up:scale)').toBeGreaterThanOrEqual(2);
  let leader: Awaited<ReturnType<typeof relayLeader>> = { holder: '', container: null };
  await expect.poll(async () => (leader = await relayLeader()).container?.name ?? `no leader (${leader.holder})`, { timeout: 30_000 })
    .toMatch(/commerce/);
  const killed = leader.container!;
  const [kafka] = await containers('kafka');

  const ev = await createSaleEvent({ ga: { capacity: 50 }, slugPrefix: 'ch20' });
  const buyers = await Promise.all(Array.from({ length: N }, () => BuyerApi.create()));
  // Kafka frozen: the leader selects the pending rows and produces them, and the produce hangs (no answer, no error):
  // the batch is in flight and never marked published
  await docker(['pause', kafka!.id]);
  let orderIds: string[];
  try {
    orderIds = await Promise.all(buyers.map((b) => buyAndPay(b, ev)));
    expect(Number(await sqlValue(`SELECT count(*) FROM commerce.outbox WHERE type = 'order.paid' AND published_at IS NULL AND key IN (${inList(orderIds)})`)))
      .toBe(N);
    await sleep(2_000); // a poll period (200 ms) and then some: the leader's batch now holds these rows
    await killContainer(killed);
  } finally {
    await docker(['unpause', kafka!.id]);
  }

  // the other replica takes the lease (≤ lease 10 s + acquire 1 s after the last renewal) and republishes the batch
  await expect.poll(async () => {
    const l = await relayLeader();
    return l.container ? (l.container.id === killed.id ? 'still the killed one' : 'other') : `none (${l.holder})`;
  }, { timeout: 45_000, intervals: [1_000] }).toBe('other');
  // the checkout goes on through the surviving replica meanwhile
  const late = await BuyerApi.create();
  orderIds.push(await buyAndPay(late, ev));
  expect((await containers('commerce')).find((c) => c.id === killed.id)?.status, 'the killed replica is still down').not.toBe('running');

  await ticketsExactlyOnce(ev, orderIds, 120_000);
  expect(Number(await sqlValue(`SELECT count(*) FROM commerce.orders WHERE show_id = '${ev.showId}' AND status IN ('PAID', 'FULFILLED')`))).toBe(N + 1);
  expect(await sqlValue(`SELECT sold_count || '/' || held_count FROM commerce.ticket_type WHERE id = '${ev.gaId}'`)).toBe(`${N + 1}/0`);
  expect(await invariantViolations()).toEqual([]);
});
