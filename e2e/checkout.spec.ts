// Web checkout e2e (GO-API-31) against `pnpm full:up` with the MOCK gateway: `pnpm e2e:checkout`
// (E2E_CHECKOUT=1 E2E_COMPOSE_PROJECT=dticket-full playwright test --project checkout). Each test creates its own
// ON_SALE event through the backoffice API (e2e/checkout-fixtures.ts); the waiting room is OFF (no live session),
// so the AdmissionGuard lets the orders through without an admission.
//   1. GA: choose 2 → "Đặt vé" → order, countdown → MOCK → the mock pay page → "Thanh toán" → /payment-result PAID.
//   2. Seated: two buyers pick the same two seats at once → one order, the other SEAT_UNAVAILABLE on its map.
//   2b. Profile: an e-mail typed at checkout (profile has none) is saved to the profile and prefilled next time.
//   3. Cancel: "Huỷ đơn" → the event page counters are back.
//   4. Hold expiry (slow, hold_ttl_seconds = 120): the countdown runs out, the order ends EXPIRED.
import { randomUUID } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import { endLiveSessions, signIn, waitForEdgeState } from '../apps/waiting-page/e2e/helpers.js';
import { BuyerApi, createSaleEvent, invariantViolations } from './checkout-fixtures.js';

test.describe.configure({ mode: 'serial' });

test.beforeAll(async () => {
  await endLiveSessions();
  await waitForEdgeState('OFF');
});

async function openCheckout(page: Page, slug: string, cid = randomUUID()): Promise<string> {
  await signIn(page, cid);
  await page.goto(`/checkout/${slug}`);
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
  return cid;
}

async function available(page: Page, slug: string): Promise<number> {
  await page.goto(`/events/${slug}`);
  const li = page.locator('.tt li[data-code="GA"]');
  await expect(li).toHaveAttribute('data-available', /^\d+$/);
  return Number(await li.getAttribute('data-available'));
}

test('GA: choose 2 → Đặt vé → countdown → mock gateway → payment result PAID', async ({ page }) => {
  const ev = await createSaleEvent({ ga: { capacity: 50, price: 250_000 } });
  const posts: { status: number; key: string; device: string; body: unknown }[] = [];
  page.on('response', async (r) => {
    const q = r.request();
    if (q.method() === 'POST' && new URL(r.url()).pathname === '/v1/me/orders') {
      posts.push({ status: r.status(), key: q.headers()['idempotency-key'] ?? '', device: q.headers()['x-device-hash'] ?? '', body: q.postDataJSON() });
    }
  });
  await openCheckout(page, ev.slug);
  const ga = page.locator('li[data-code="GA"]');
  await expect(ga.locator('.tt-meta')).toContainText('Còn 50 vé');
  await ga.getByRole('button', { name: 'Thêm 1 Vé thường' }).click();
  await ga.getByRole('button', { name: 'Thêm 1 Vé thường' }).click();
  await expect(page.locator('#qty-' + ev.gaId)).toHaveText('2');
  await expect(page.locator('#sum')).toContainText('500.000');
  await page.getByRole('button', { name: 'Đặt vé' }).click();

  await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
  await expect(page.locator('body')).toHaveAttribute('data-result', '201');
  await expect(page.locator('#order-id')).toHaveText(/^[0-9a-f-]{36}$/);
  await expect(page.locator('#order-status')).toHaveText('CHỜ THANH TOÁN');
  await expect(page.locator('#countdown')).toHaveText(/^(10:00|09:[0-5]\d)$/);
  await expect(page.locator('#items li')).toHaveCount(2);
  await expect(page.locator('#total')).toContainText('500.000');
  expect(posts).toHaveLength(1);
  expect(posts[0]!.status).toBe(201);
  expect(posts[0]!.body).toEqual({ showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty: 2 }] }); // no Turnstile key: no token
  expect(posts[0]!.device).toMatch(/^[0-9a-f]{32}$/);
  const orderId = (await page.locator('#order-id').textContent())!;

  // a reload shows the same order (no new POST)
  await page.reload();
  await expect(page.locator('#order-id')).toHaveText(orderId);
  expect(posts).toHaveLength(1);

  // MOCK (the only method of a pages:build bundle) → the mock gateway's page → Pay
  await expect(page.getByLabel('Thanh toán thử (dev)')).toBeChecked();
  // accounts often have no e-mail: the payment step asks where the tickets go
  await page.getByLabel('Email nhận vé').fill('buyer-e2e@example.com');
  await page.getByRole('button', { name: /^Thanh toán 500\.000/ }).click();
  await page.waitForURL((u) => u.pathname === '/v1/payments/mock/pay');
  await page.getByRole('button', { name: 'Thanh toán', exact: true }).click();
  await page.waitForURL((u) => u.pathname === '/payment-result' && u.searchParams.get('orderId') === orderId);
  await expect(page.locator('body')).toHaveAttribute('data-state', 'PAID', { timeout: 30_000 });
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Thanh toán thành công');
  await expect(page.locator('#order-status')).toHaveText('ĐÃ THANH TOÁN');
  // settled: the checkout of this event starts from a new choice
  expect(await page.evaluate((s) => sessionStorage.getItem(`dt_order:${s}`), ev.slug)).toBeNull();
  // the detail may sit ≤ 1 s in the browser cache (01 §2.5, Cache-Control max-age=1): poll a few seconds, no more
  await expect.poll(() => available(page, ev.slug), { timeout: 5_000 }).toBe(48);
  expect(await invariantViolations()).toEqual([]);
});

test('profile: a buyer with no e-mail pays with one typed at checkout → it lands on the profile; the next order prefills it', async ({ page }) => {
  const ev = await createSaleEvent({ ga: { capacity: 50, price: 250_000 } });
  const cid = await openCheckout(page, ev.slug);
  const buyer = await BuyerApi.create(cid);
  const before = await buyer.call<{ email: string | null }>('GET', '/v1/me');
  expect(before.status).toBe(200);
  expect(before.body.email).toBeNull();

  const order = async (): Promise<string> => {
    await page.getByRole('button', { name: 'Thêm 1 Vé thường' }).click();
    await page.getByRole('button', { name: 'Đặt vé' }).click();
    await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
    await expect(page.locator('#buyer-sec')).toBeVisible();
    return (await page.locator('#order-id').textContent())!;
  };
  const payMock = async (orderId: string) => {
    await page.getByRole('button', { name: /^Thanh toán 250\.000/ }).click();
    await page.waitForURL((u) => u.pathname === '/v1/payments/mock/pay');
    await page.getByRole('button', { name: 'Thanh toán', exact: true }).click();
    await page.waitForURL((u) => u.pathname === '/payment-result' && u.searchParams.get('orderId') === orderId);
    await expect(page.locator('body')).toHaveAttribute('data-state', 'PAID', { timeout: 30_000 });
  };

  const first = await order();
  await expect(page.locator('#buyer-email')).toHaveValue('');
  await expect(page.locator('#edit-profile')).toHaveAttribute('href', `/account?next=${encodeURIComponent('/checkout/' + ev.slug)}`);
  await page.getByLabel('Email nhận vé').fill('typed-e2e@example.com');
  await payMock(first);
  await expect.poll(async () => (await buyer.call<{ email: string | null }>('GET', '/v1/me')).body.email, { timeout: 10_000 }).toBe('typed-e2e@example.com');

  await page.goto(`/checkout/${ev.slug}`);
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
  const second = await order();
  expect(second).not.toBe(first);
  await expect(page.locator('#buyer-email')).toHaveValue('typed-e2e@example.com');
  await expect(page.locator('#buyer-email-shown')).toHaveText('typed-e2e@example.com');
  // a different typed e-mail never overwrites the profile's
  await page.getByLabel('Email nhận vé').fill('other-e2e@example.com');
  await payMock(second);
  expect((await buyer.call<{ email: string | null }>('GET', '/v1/me')).body.email).toBe('typed-e2e@example.com');
  expect(await invariantViolations()).toEqual([]);
});

test('seated: two buyers take the same two seats at once → one order, the other SEAT_UNAVAILABLE', async ({ browser }) => {
  const ev = await createSaleEvent({ seats: 6 });
  const ctxA = await browser.newContext();
  const ctxB = await browser.newContext();
  try {
    const [a, b] = [await ctxA.newPage(), await ctxB.newPage()];
    for (const p of [a, b]) {
      await openCheckout(p, ev.slug);
      await expect(p.locator('#seatmap [data-seat]')).toHaveCount(6);
      // keyboard: focus a seat, Space / Enter toggle it; aria-pressed follows
      const s3 = p.getByRole('button', { name: 'Hàng A ghế 3' });
      const s4 = p.getByRole('button', { name: 'Hàng A ghế 4' });
      await s3.focus();
      await p.keyboard.press('Space');
      await s4.focus();
      await p.keyboard.press('Enter');
      await expect(s3).toHaveAttribute('aria-pressed', 'true');
      await expect(s4).toHaveAttribute('aria-pressed', 'true');
      await expect(p.locator('#seat-count')).toHaveText('Đã chọn 2 ghế');
      await expect(p.locator('#sum')).toContainText('3.000.000');
    }
    await Promise.all([a.locator('#place').click(), b.locator('#place').click()]);
    const outcome = async (p: Page) => {
      await expect(p.locator('body')).toHaveAttribute('data-result', /^(201|SEAT_UNAVAILABLE)$/, { timeout: 30_000 });
      return p.locator('body').getAttribute('data-result');
    };
    const results = [await outcome(a), await outcome(b)];
    expect([...results].sort()).toEqual(['201', 'SEAT_UNAVAILABLE']); // a copy: results[0] still says who lost
    const loser = results[0] === 'SEAT_UNAVAILABLE' ? a : b;
    const winner = loser === a ? b : a;
    await expect(winner.locator('#items li')).toHaveCount(2);
    await expect(loser.getByRole('alert')).toHaveText('Một số ghế vừa có người chọn. Vui lòng chọn ghế khác.');
    // the loser's map shows both seats taken (marked, then reloaded) and nothing chosen
    for (const n of ['3', '4']) {
      await expect(loser.getByRole('button', { name: `Hàng A ghế ${n}` })).toHaveAttribute('aria-disabled', 'true');
      await expect(loser.getByRole('button', { name: `Hàng A ghế ${n}` })).toHaveAttribute('aria-pressed', 'false');
    }
    await expect(loser.locator('#seat-count')).toHaveText('Chưa chọn ghế nào');
    // the loser picks two others and gets them
    await loser.getByRole('button', { name: 'Hàng A ghế 1' }).click();
    await loser.getByRole('button', { name: 'Hàng A ghế 2' }).click();
    await loser.locator('#place').click();
    await expect(loser.locator('body')).toHaveAttribute('data-result', '201');
    expect(await invariantViolations()).toEqual([]);
  } finally {
    await ctxA.close();
    await ctxB.close();
  }
});

test('seated, live: a seat another buyer takes turns grey on an open map; a chosen one is dropped with a note', async ({ browser }) => {
  const ev = await createSaleEvent({ seats: 6 });
  const ctxA = await browser.newContext();
  const ctxB = await browser.newContext();
  try {
    const [a, b] = [await ctxA.newPage(), await ctxB.newPage()];
    await openCheckout(a, ev.slug);
    await openCheckout(b, ev.slug); // B's map is drawn now, every seat free
    const seat = (p: Page, n: string) => p.getByRole('button', { name: `Hàng A ghế ${n}` });
    await seat(b, '5').click(); // B is holding A5 in its selection (not ordered yet)
    await expect(seat(b, '5')).toHaveAttribute('aria-pressed', 'true');
    await seat(a, '5').click();
    await seat(a, '6').click();
    await a.locator('#place').click();
    await expect(a.locator('body')).toHaveAttribute('data-result', '201');
    // without a reload, B's map catches up within a few seconds: A6 grey, A5 unselected with a note
    await expect(seat(b, '6')).toHaveAttribute('aria-disabled', 'true', { timeout: 15_000 });
    await expect(seat(b, '5')).toHaveAttribute('aria-pressed', 'false');
    await expect(seat(b, '5')).toHaveAttribute('aria-disabled', 'true');
    await expect(b.locator('#error')).toHaveText('Hàng A ghế 5 vừa có người giữ nên đã được bỏ chọn. Vui lòng chọn ghế khác.');
    await expect(b.locator('#seat-count')).toHaveText('Chưa chọn ghế nào');
    await seat(b, '6').click({ force: true }); // a click on a grey seat does nothing
    await expect(seat(b, '6')).toHaveAttribute('aria-pressed', 'false');
    expect(await invariantViolations()).toEqual([]);
  } finally {
    await ctxA.close();
    await ctxB.close();
  }
});

test('cancel: "Huỷ đơn" gives the tickets back (event page counters)', async ({ page, context }) => {
  const ev = await createSaleEvent({ ga: { capacity: 20 } });
  const info = await context.newPage();
  // the counts are commerce's availability snapshots (≤ ~1 s behind): poll right after a change
  await expect.poll(() => available(info, ev.slug), { timeout: 3_000 }).toBe(20);
  await openCheckout(page, ev.slug);
  const more = page.getByRole('button', { name: 'Thêm 1 Vé thường' });
  for (let i = 0; i < 3; i++) await more.click();
  await page.getByRole('button', { name: 'Đặt vé' }).click();
  await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
  await expect.poll(() => available(info, ev.slug)).toBe(17);

  await page.getByRole('button', { name: 'Huỷ đơn' }).click();
  await expect(page.locator('body')).toHaveAttribute('data-result', 'CANCELLED');
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
  await expect(page.locator('#result')).toHaveText('Đã huỷ đơn. Vé đã được trả lại.');
  await expect(page.locator('li[data-code="GA"] .tt-meta')).toContainText('Còn 20 vé');
  await expect.poll(() => available(info, ev.slug)).toBe(20);
  expect(await page.evaluate((s) => sessionStorage.getItem(`dt_order:${s}`), ev.slug)).toBeNull();
  expect(await invariantViolations()).toEqual([]);
});

test('hold expiry: the countdown runs out (hold_ttl_seconds = 120) → EXPIRED', async ({ page }) => {
  test.slow(); // ~2.5 min
  test.setTimeout(6 * 60_000);
  const ev = await createSaleEvent({ ga: { capacity: 10 }, holdTtlSeconds: 120 });
  const cid = await openCheckout(page, ev.slug);
  await page.getByRole('button', { name: 'Thêm 1 Vé thường' }).click();
  await page.getByRole('button', { name: 'Đặt vé' }).click();
  await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
  await expect(page.locator('#countdown')).toHaveText(/^0[12]:[0-5]\d$/);
  const orderId = (await page.locator('#order-id').textContent())!;

  await expect(page.locator('body')).toHaveAttribute('data-result', 'EXPIRED', { timeout: 150_000 });
  await expect(page.locator('#countdown')).toHaveText('00:00');
  await expect(page.locator('#pay')).toBeDisabled();
  await expect(page.locator('#detail')).toHaveText('Đã hết thời gian giữ vé. Vui lòng chọn lại.');
  await expect(page.locator('#pick-again')).toBeVisible();

  // the api expires it (hold.expire job) and gives the ticket back
  const buyer = await BuyerApi.create(cid);
  await expect.poll(async () => (await buyer.get(orderId)).body?.status, { timeout: 60_000, intervals: [2_000] }).toBe('EXPIRED');
  await page.goto(`/payment-result?orderId=${orderId}`);
  await expect(page.locator('body')).toHaveAttribute('data-state', 'EXPIRED');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Đơn đã hết hạn giữ chỗ');
  await expect.poll(() => available(page, ev.slug), { timeout: 5_000 }).toBe(10); // ≤ 1 s browser cache
  expect(await invariantViolations()).toEqual([]);
});
