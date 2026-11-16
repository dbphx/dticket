// Task 12 e2e against the running local stack (`pnpm dev`): nginx :8080 → queue-http, api-stub,
// mock-identity. Sessions are created through the admin API; nothing here slows the controller tick.
import { randomUUID } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import {
  action, apiJoin, createSession, endLiveSessions, jwtPayload, loginVia, patchSession, redisFlushAll, token,
  waitForEdgeState, waitForState, withControllerStopped,
} from './helpers.js';

const WAITING_URL = '/waiting?return=%2Fdemo-checkout.html&fastgen=1';
const MIN = 60_000;

function countStatusPolls(page: Page): { n: number } {
  const c = { n: 0 };
  page.on('request', (r) => { if (new URL(r.url()).pathname === '/wr/v1/status') c.n++; });
  return c;
}

async function ticketInStorage(page: Page): Promise<{ seq: number | null; status: string } | null> {
  return page.evaluate(() => {
    try { return JSON.parse(localStorage.getItem('dt_wr_ticket') ?? 'null'); } catch { return null; }
  });
}

/** Ends on the demo checkout with an order; returns the admission the waiting page handed over. */
async function expectOrderCreated(page: Page): Promise<string> {
  await page.waitForURL('**/demo-checkout.html', { timeout: 60_000 });
  await expect(page.locator('#result')).toHaveText(/^Đã tạo đơn [0-9a-f-]{36}$/, { timeout: 15_000 });
  await expect(page.locator('body')).toHaveAttribute('data-result', '201');
  const adm = await page.evaluate(() => JSON.parse(sessionStorage.getItem('dt_wr_admission') ?? 'null') as { admission: string } | null);
  expect(adm?.admission).toBeTruthy();
  return adm!.admission;
}

test.describe.configure({ mode: 'serial' });

test.afterAll(async () => {
  await endLiveSessions();
});

test('Review#4: no session → redirected to return URL immediately', async ({ page }) => {
  await endLiveSessions();
  await waitForEdgeState('OFF');
  const toLogin: string[] = [];
  page.on('request', (r) => { if (r.url().includes('/dev/login')) toLogin.push(r.url()); });
  const t0 = Date.now();
  await page.goto('/waiting?return=%2Fdemo-checkout.html%3Fr4%3D1');
  await page.waitForURL('**/demo-checkout.html?r4=1', { timeout: 5_000 });
  expect(Date.now() - t0).toBeLessThan(5_000);
  expect(toLogin).toEqual([]); // OFF never asks the visitor to log in
});

test('W16: prequeue → open → called → redeem → POST /v1/me/orders 201, with reload and two tabs', async ({ context, page }) => {
  await endLiveSessions();
  const now = Date.now();
  // opensAt far enough for a visible countdown; `open` pulls it forward. High rate: called within seconds.
  const s = await createSession({ prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 200 });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await waitForEdgeState('PREQUEUE', s.epoch);

  // a few others in the pre-queue too (shuffled with us at opening)
  for (let i = 0; i < 3; i++) await apiJoin(await token());

  const cid = randomUUID();
  const joinsA: string[] = [];
  page.on('request', (r) => { if (new URL(r.url()).pathname === '/wr/v1/join') joinsA.push(r.method()); });

  // not logged in → mock-identity login → back with #token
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
  expect(counts[1]).toBeGreaterThanOrEqual(3);
  expect(counts[1]).toBeLessThanOrEqual(4);
  // both tabs keep rendering (the follower from the leader's broadcasts)
  await expect(tabB.locator('#headline')).toHaveText(/tới giờ mở bán/);
  await tabB.close();

  // open → OPENING → numbers handed out (gen change → me()) → called → auto-redeem → checkout
  await action(s.id, 'open');
  const admission = await expectOrderCreated(page);
  const claims = jwtPayload(admission);
  expect(claims.sub).toBe(cid);
  expect(typeof claims.seq).toBe('number');
});

test('W16b: FLUSHALL redis mid-wait → page shows reconnecting, then same seq resumes, then admitted', async ({ page }) => {
  await endLiveSessions();
  const now = Date.now();
  // rate 1 → ceil(1/0.8) = 2 numbers called per 1 s tick: 20 people ahead ≈ 10 s of waiting
  const s = await createSession({ prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 1 });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await action(s.id, 'open');
  await waitForState(s.id, 'ACTIVE');
  await waitForEdgeState('ACTIVE', s.epoch);

  // 20 others join first, so we wait behind them
  const tokens = await Promise.all(Array.from({ length: 20 }, () => token()));
  for (const t of tokens) await apiJoin(t);

  const cid = randomUUID();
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
  const admission = await expectOrderCreated(page);
  const claims = jwtPayload(admission);
  expect(claims.sub).toBe(cid);
  expect(claims.seq).toBe(seq); // same seq resumed after the Redis loss
});
