// Per-event waiting rooms (GO-API-53/54): each event's session runs in its own queue (queue id = event id).
// Two ON_SALE events E1, E2, each with a live session capped at one buyer at a time (maxActive 1): buyer A queues
// for E1 and buyer B for E2 from the buyer site's link (/waiting?return=/checkout/{slug}&event={id}); both are
// admitted at once (one shared queue with cap 1 would hold B back). A's E1 admission does not buy E2 (the api
// guard resolves E2's queue → 403 ADMISSION_INVALID). The staff switch (POST …/events/{id}/on) gates an event the
// same way; `main` gates no event (GO-API-73).
// Runs against `pnpm full:up` (createSaleEvent seeds a venue through psql in the compose project).
import { randomUUID } from 'node:crypto';
import { expect, test, type Browser, type Page } from '@playwright/test';
import { createSaleEvent, type SaleEvent } from '../../../e2e/checkout-fixtures.js';
import {
  EDGE_URL, action, bookOne, createSession, endLiveSessions, gateOff, jwtPayload, liveStats, loginVia, openGate, token, waitForEdgeState,
  waitForState,
  type Session,
} from './helpers.js';

const MIN = 60_000;
const waitingUrl = (e: SaleEvent) =>
  `/waiting?return=${encodeURIComponent(`/checkout/${e.slug}`)}&event=${e.eventId}&fastgen=1`;

let e1: SaleEvent;
let e2: SaleEvent;

/** A live (ACTIVE) session for `eventId` (main without one), served by the edge for that event's page. */
async function liveSession(eventId: string | null, rate = 200, maxActive = 1): Promise<Session> {
  const now = Date.now();
  const s = await createSession({
    ...(eventId ? { eventId } : {}), prequeueAt: new Date(now + 5 * MIN).toISOString(), opensAt: new Date(now + 10 * MIN).toISOString(),
    rate, maxActive,
  });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await action(s.id, 'open');
  await waitForState(s.id, 'ACTIVE');
  return s;
}

/** A buyer in their own browser context on `e`'s waiting page, signed in, joined (JOIN clicked if offered), until the checkout. */
async function queueFor(browser: Browser, e: SaleEvent, cid: string): Promise<Page> {
  const page = await (await browser.newContext({ locale: 'vi-VN' })).newPage();
  await page.goto(waitingUrl(e));
  await loginVia(page, cid);
  await expect.poll(async () => {
    if (page.url().includes(`/checkout/${e.slug}`)) return 'checkout';
    const view = await page.locator('body').getAttribute('data-view').catch(() => null);
    // a bounded click: since the Turnstile step before join (GO-API-132) the button stays disabled on the JOIN view
    // while the widget runs, and an unbounded click on it would outlive the page's move to the checkout
    if (view === 'JOIN') await page.locator('#join').click({ timeout: 1_000 }).catch(() => {});
    return view ?? 'loading';
  }, { timeout: 60_000, intervals: [300] }).toBe('checkout');
  return page;
}

/** The admission JWT the waiting page handed to the checkout of `e` (sessionStorage `dt_wr_admission`, until the order uses it). */
async function admissionOn(page: Page, e: SaleEvent): Promise<string> {
  await page.waitForURL(`**/checkout/${e.slug}`, { timeout: 30_000 });
  let adm: string | null = null;
  await expect.poll(async () => (adm = await page.evaluate(() => {
    try { return (JSON.parse(sessionStorage.getItem('dt_wr_admission') ?? 'null') as { admission?: string } | null)?.admission ?? null; } catch { return null; }
  })), { timeout: 10_000 }).toBeTruthy();
  return adm!;
}

/** POST /v1/me/orders for one GA ticket of `e` with this admission (header; '' = none); a 201 is cancelled right away. */
async function order(accessToken: string, e: SaleEvent, admission: string): Promise<{ status: number; code: string | null }> {
  const r = await fetch(`${EDGE_URL}/v1/me/orders`, {
    method: 'POST',
    headers: { authorization: `Bearer ${accessToken}`, 'content-type': 'application/json', 'idempotency-key': randomUUID(),
      ...(admission ? { 'x-admission-token': admission } : {}) },
    body: JSON.stringify({ showId: e.showId, items: [{ ticketTypeId: e.gaId, qty: 1 }] }),
  });
  const body = (await r.json().catch(() => null)) as { orderId?: string; error?: { code?: string } } | null;
  if (r.status === 201 && body?.orderId) {
    await fetch(`${EDGE_URL}/v1/me/orders/${body.orderId}/cancel`, {
      method: 'POST', headers: { authorization: `Bearer ${accessToken}`, 'idempotency-key': randomUUID() },
    });
  }
  return { status: r.status, code: body?.error?.code ?? null };
}

test.describe.configure({ mode: 'serial' });

test.beforeAll(async () => {
  await endLiveSessions();
  [e1, e2] = await Promise.all([
    createSaleEvent({ ga: { capacity: 20 }, slugPrefix: 'e2e-per-event-1' }),
    createSaleEvent({ ga: { capacity: 20 }, slugPrefix: 'e2e-per-event-2' }),
  ]);
});

test.afterAll(async () => {
  await endLiveSessions();
});

test('two events, two queues: A (E1) and B (E2) admitted at once with maxActive 1 each; A\'s admission on E2 → ADMISSION_INVALID',
  async ({ browser }) => {
    const [s1, s2] = await Promise.all([liveSession(e1.eventId), liveSession(e2.eventId)]);
    await waitForEdgeState('ACTIVE', s1.epoch, 30_000, { event: e1.eventId, qid: e1.eventId });
    await waitForEdgeState('ACTIVE', s2.epoch, 30_000, { event: e2.eventId, qid: e2.eventId });
    // the main status is not affected by the event queues
    await waitForEdgeState('OFF');

    const cidA = randomUUID();
    const cidB = randomUUID();
    const [a, b] = await Promise.all([queueFor(browser, e1, cidA), queueFor(browser, e2, cidB)]);
    // each was admitted by its event's own queue (claim qid), not by main
    const [admA, admB] = await Promise.all([admissionOn(a, e1), admissionOn(b, e2)]);
    const ca = jwtPayload(admA);
    const cb = jwtPayload(admB);
    expect([ca.sub, ca.qid]).toEqual([cidA, e1.eventId]);
    expect([cb.sub, cb.qid]).toEqual([cidB, e2.eventId]);

    // both are inside at the same time: each queue's single slot is taken by its own buyer
    for (const s of [s1, s2]) expect((await liveStats(s.id)).activeAdmissions).toBe(1);

    // A's E1 admission does not buy E2 (the guard resolves E2's queue); it does buy E1
    const tokA = await token(cidA);
    expect(await order(tokA, e2, admA)).toEqual({ status: 403, code: 'ADMISSION_INVALID' });
    expect(await order(tokA, e1, admA)).toEqual({ status: 201, code: null });
    // B books on its checkout page (the page's own order)
    await bookOne(b);
    await expect(b.locator('body')).toHaveAttribute('data-result', '201', { timeout: 15_000 });

    await action(s1.id, 'end', { force: true, reason: 'e2e per-event' });
    await action(s2.id, 'end', { force: true, reason: 'e2e per-event' });
    await a.context().close();
    await b.context().close();
  });

test('the event\'s waiting room switched on: its page waits in the event\'s own queue and buys; main stays off', async ({ browser }) => {
  await endLiveSessions();
  const g = await openGate(e1.eventId, { maxActive: 50 });
  await waitForEdgeState('OFF'); // the switch does not touch main

  const cid = randomUUID();
  const page = await queueFor(browser, e1, cid);
  const adm = await admissionOn(page, e1);
  const c = jwtPayload(adm);
  expect(c.sub).toBe(cid);
  expect(c.qid).toBe(e1.eventId);
  expect((await liveStats(g.id)).activeAdmissions).toBe(1);
  // without the admission the order is refused while the gate is on
  expect(await order(await token(randomUUID()), e1, '')).toEqual({ status: 403, code: 'ADMISSION_REQUIRED' });
  await bookOne(page);
  await expect(page.locator('body')).toHaveAttribute('data-result', '201', { timeout: 15_000 });
  await gateOff(e1.eventId);
  await page.context().close();
});
