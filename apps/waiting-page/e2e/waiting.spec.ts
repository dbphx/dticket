// Task 12 e2e against the running local stack (`pnpm dev`): nginx :8080 → queue-http, the Go api
// (orders + identity dev endpoints). Sessions are created through the admin API; nothing here slows the controller tick.
// See README.md here: `pnpm dev` must be running; `pnpm e2e` builds dist/ first.
//
// Platform note: W16b pauses the queue controller with SIGSTOP/SIGCONT and finds its process with `lsof`
// (macOS/Linux only). It is skipped on Windows or when lsof is missing.
//
// Every session here is the seeded event's own waiting room (eventId = SEED_EVENT, queue id = the event id): the
// site-wide `main` queue gates no event's orders (GO-API-73), so a buyer who reaches the checkout through it would
// buy without an admission.
import { randomUUID } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import {
  SEED_EVENT, action, apiJoin, bookOne, canPauseController, createSession, endLiveSessions, jwtPayload, loginVia, patchSession,
  redisFlushAll, token, waitForEdgeState, waitForState, withControllerStopped,
} from './helpers.js';

/** The waiting page returns to the web checkout of a seeded ON_SALE event (apps/web, Plan 2 Task 6). */
const CHECKOUT_PATH = '/checkout/dem-nhac-mua-ha';
const WAITING_URL = `/waiting?return=${encodeURIComponent(CHECKOUT_PATH)}&event=${SEED_EVENT}&fastgen=1`;
/** The edge serves `state` (of epoch `ep`) for the seeded event's page, from its own queue. */
const edgeAt = (state: string, ep: number) => waitForEdgeState(state, ep, 30_000, { event: SEED_EVENT, qid: SEED_EVENT });
const MIN = 60_000;

function countStatusPolls(page: Page): { n: number } {
  const c = { n: 0 };
  page.on('request', (r) => { if (new URL(r.url()).pathname === '/wr/v1/status') c.n++; });
  return c;
}

async function ticketInStorage(page: Page): Promise<{ seq: number | null; status: string } | null> {
  return page.evaluate((ev) => {
    try { return JSON.parse(localStorage.getItem(`dt_wr_ticket:${ev}`) ?? 'null'); } catch { return null; }
  }, SEED_EVENT);
}

/** Records the X-Admission-Token of every POST /v1/me/orders the page makes (attach before it can happen). */
function watchOrders(page: Page): string[] {
  const tokens: string[] = [];
  page.on('request', (r) => {
    if (r.method() === 'POST' && new URL(r.url()).pathname === '/v1/me/orders') tokens.push(r.headers()['x-admission-token'] ?? '');
  });
  return tokens;
}

/** Ends on the web checkout, books one GA ticket ("Đặt vé"), exactly one order; returns its admission. */
async function expectOrderCreated(page: Page, orders: string[]): Promise<string> {
  await page.waitForURL(`**${CHECKOUT_PATH}`, { timeout: 60_000 });
  expect(orders).toHaveLength(0); // the checkout orders only when the buyer presses "Đặt vé"
  await bookOne(page);
  await expect(page.locator('#order-id')).toHaveText(/^[0-9a-f-]{36}$/, { timeout: 15_000 });
  await expect(page.locator('body')).toHaveAttribute('data-result', '201');
  expect(orders).toHaveLength(1);
  expect(orders[0]).toBeTruthy();
  // kept after the order: the guard's hold budget lets the same admission order again after a cancel
  expect(await page.evaluate(() => sessionStorage.getItem('dt_wr_admission'))).toContain(orders[0]!);
  return orders[0]!;
}

test.describe.configure({ mode: 'serial' });

test.afterAll(async () => {
  await endLiveSessions();
});

test('Review#4: no session → redirected to return URL immediately', async ({ page }) => {
  await endLiveSessions();
  await waitForEdgeState('OFF');
  const toLogin: string[] = [];
  page.on('request', (r) => { if (new URL(r.url()).pathname === '/login') toLogin.push(r.url()); });
  const t0 = Date.now();
  await page.goto('/waiting?return=%2Fevents%3Fr4%3D1');
  await page.waitForURL('**/events?r4=1', { timeout: 5_000 });
  expect(Date.now() - t0).toBeLessThan(5_000);
  expect(toLogin).toEqual([]); // OFF never asks the visitor to log in
});

test('W16: prequeue → open → called → redeem → POST /v1/me/orders 201, with reload and two tabs', async ({ context, page }) => {
  await endLiveSessions();
  const now = Date.now();
  // opensAt far enough for a visible countdown; `open` pulls it forward. High rate: called within seconds.
  const s = await createSession({ eventId: SEED_EVENT, prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 200 });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await edgeAt('PREQUEUE', s.epoch);

  // a few others in the pre-queue too (shuffled with us at opening)
  for (let i = 0; i < 3; i++) await apiJoin(await token(), SEED_EVENT);

  const cid = randomUUID();
  const orders = watchOrders(page);
  const joinsA: string[] = [];
  page.on('request', (r) => { if (new URL(r.url()).pathname === '/wr/v1/join') joinsA.push(r.method()); });

  // not logged in → web /login?next= → back (token handed over as #token)
  await page.goto(WAITING_URL);
  await loginVia(page, cid);

  // PREQUEUE: countdown, fairness note, auto-join right after login (no click)
  await expect(page.locator('body')).toHaveAttribute('data-view', 'PREQUEUE');
  await expect(page.locator('#headline')).toHaveText(/^Còn \d\d:\d\d tới giờ mở bán$/);
  await expect(page.locator('#note')).toHaveText('Vào sớm không có lợi thế — mọi người vào trước giờ mở được xếp ngẫu nhiên');
  await expect.poll(() => ticketInStorage(page)).toMatchObject({ status: 'PRE', seq: null });
  await expect(page.locator('#join')).toBeHidden();
  await expect(page.locator('#leave')).toBeVisible();
  expect(joinsA).toEqual(['POST']);

  // reload mid-wait: same ticket, no second join, still in the pre-queue
  await page.reload();
  await expect(page.locator('body')).toHaveAttribute('data-view', 'PREQUEUE');
  await expect(page.locator('#detail')).toHaveText('Bạn đã ở trong hàng chờ. Khi mở bán, bạn sẽ được xếp thứ tự.');
  await page.waitForTimeout(1_500);
  expect(joinsA).toEqual(['POST']);

  // second tab of the same account: shares the ticket; only one tab polls /status
  const tabB = await context.newPage();
  await tabB.goto(WAITING_URL);
  await loginVia(tabB, cid); // the access token is per tab (sessionStorage)
  await expect(tabB.locator('body')).toHaveAttribute('data-view', 'PREQUEUE');
  await expect(tabB.locator('#join')).toBeHidden(); // ticket shared through localStorage
  await page.waitForTimeout(4_000); // let the election settle
  const pollsA = countStatusPolls(page);
  const pollsB = countStatusPolls(tabB);
  await page.waitForTimeout(10_000);
  const counts = [pollsA.n, pollsB.n].sort((x, y) => x - y);
  expect(counts[0], `status requests per tab in 10 s: A=${pollsA.n} B=${pollsB.n}`).toBe(0);
  // 10 s at 3 s ±10 % is 3–4 polls; allow 2–5 for timer slack on a loaded machine
  expect(counts[1]).toBeGreaterThanOrEqual(2);
  expect(counts[1]).toBeLessThanOrEqual(5);
  // both tabs keep rendering (the follower from the leader's broadcasts)
  await expect(tabB.locator('#headline')).toHaveText(/tới giờ mở bán/);
  await tabB.close();

  // open → OPENING → numbers handed out (gen change → me()) → called → auto-redeem → checkout
  await action(s.id, 'open');
  const admission = await expectOrderCreated(page, orders);
  const claims = jwtPayload(admission);
  expect(claims.sub).toBe(cid);
  expect(typeof claims.seq).toBe('number');
  expect(claims.qid).toBe(SEED_EVENT); // the event's own queue admitted it
});

test('W16b: FLUSHALL redis mid-wait → page shows reconnecting, then same seq resumes, then admitted', async ({ page }) => {
  test.skip(!canPauseController(), 'needs lsof and POSIX signals (macOS/Linux) to pause the controller');
  await endLiveSessions();
  const now = Date.now();
  // rate 1 → ceil(1/0.8) = 2 numbers called per 1 s tick: 20 people ahead ≈ 10 s of waiting
  const s = await createSession({ eventId: SEED_EVENT, prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 1 });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await action(s.id, 'open');
  await waitForState(s.id, 'ACTIVE');
  await edgeAt('ACTIVE', s.epoch);

  // 20 others join first, so we wait behind them
  const tokens = await Promise.all(Array.from({ length: 20 }, () => token()));
  for (const t of tokens) await apiJoin(t, SEED_EVENT);

  const cid = randomUUID();
  const orders = watchOrders(page);
  await page.goto(WAITING_URL);
  await loginVia(page, cid);
  // ACTIVE without a ticket → join button (a just-opened edge may still serve the PREQUEUE body for a
  // moment, in which case the page auto-joins instead; either way we land behind the 20)
  await expect(page.locator('body')).toHaveAttribute('data-view', /^(JOIN|WAITING|OPENING)$/);
  if ((await page.locator('body').getAttribute('data-view')) === 'JOIN') await page.locator('#join').click();
  await expect(page.locator('body')).toHaveAttribute('data-view', 'WAITING');
  await expect(page.locator('#headline')).toHaveText(/^Có [\d.]+ người trước bạn$/);
  await expect(page.locator('#eta')).toHaveText(/^Thời gian chờ ước tính: /);
  const seq = Number(await page.locator('body').getAttribute('data-seq'));
  expect(seq).toBeGreaterThan(20);

  await withControllerStopped(async () => {
    redisFlushAll();
    // the origin has no status now (503); the edge keeps serving the last body (stale-if-error), so the
    // page notices through updatedAt growing older than 15 s (§7.1) and keeps its ticket
    await expect(page.locator('#headline')).toHaveText('Đang kết nối lại…', { timeout: 30_000 });
    await expect(page.locator('body')).toHaveAttribute('data-view', 'RECOVERING');
    expect((await ticketInStorage(page))?.seq).toBe(seq);
  });

  // Test speed: at rate 1 the never-redeeming fillers soon trip the backlog brake (backlog > rate × 10,
  // §6.3) and stepping pauses for up to a minute; a higher rate now lets the queue reach us in seconds.
  await patchSession(s.id, { rate: 50, confirm: true });

  // controller resumes → recovery from PG (gen bumps) → page re-syncs with me() → same number, admitted
  await expect(page.locator('body')).not.toHaveAttribute('data-view', 'RECOVERING', { timeout: 30_000 });
  const admission = await expectOrderCreated(page, orders);
  const claims = jwtPayload(admission);
  expect(claims.sub).toBe(cid);
  expect(claims.seq).toBe(seq); // same seq resumed after the Redis loss
});

test('W16c: one account, two tabs, called → only the leader redeems → exactly one POST /v1/me/orders', async ({ context }) => {
  await endLiveSessions();
  const now = Date.now();
  const s = await createSession({ eventId: SEED_EVENT, prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 200 });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await action(s.id, 'open');
  await waitForState(s.id, 'ACTIVE');
  await edgeAt('ACTIVE', s.epoch);

  const orders: string[] = [];
  const redeems: string[] = [];
  context.on('request', (r) => {
    const path = new URL(r.url()).pathname;
    if (r.method() === 'POST' && path === '/v1/me/orders') orders.push(r.url());
    if (r.method() === 'POST' && path === '/wr/v1/redeem') redeems.push(r.url());
  });

  const cid = randomUUID();
  const a = await context.newPage();
  await a.goto(WAITING_URL);
  await loginVia(a, cid);
  const b = await context.newPage();
  await b.goto(WAITING_URL);
  await loginVia(b, cid);
  for (const p of [a, b]) await expect(p.locator('body')).toHaveAttribute('data-view', /^(JOIN|WAITING|OPENING|PREQUEUE)$/);
  await a.waitForTimeout(4_000); // leader election settles

  // join in one tab; at rate 200 the number is called at the next tick
  if ((await a.locator('body').getAttribute('data-view')) === 'JOIN') await a.locator('#join').click();

  // exactly one tab goes to checkout and creates the order ("Đặt vé"); the other says so and stays
  await expect.poll(() => [a, b].filter((p) => p.url().includes(CHECKOUT_PATH)).length, { timeout: 30_000 }).toBe(1);
  const onCheckout = [a, b].filter((p) => p.url().includes(CHECKOUT_PATH));
  expect(onCheckout).toHaveLength(1);
  const leader = onCheckout[0]!;
  await bookOne(leader);
  await expect.poll(() => orders.length, { timeout: 30_000 }).toBe(1);
  const follower = leader === a ? b : a;
  await expect(leader.locator('body')).toHaveAttribute('data-result', '201');
  await expect(follower.locator('#detail')).toHaveText('Đã mở trang thanh toán ở tab khác');
  await expect(follower.locator('#open-here')).toBeVisible();
  await expect(follower.locator('#open-here')).toHaveText('Mở ở tab này');
  await expect(follower.locator('body')).toHaveAttribute('data-other-tab', '1');

  // the follower became the leader when the other tab left; it still must not redeem or order
  await follower.waitForTimeout(8_000);
  expect(follower.url()).toContain('/waiting');
  expect(orders).toHaveLength(1);
  expect(redeems).toHaveLength(1);
});
