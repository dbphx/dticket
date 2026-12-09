// Buyer web flow (Plan 2 Task 6) against the running local stack (`pnpm dev`, catalog seeded):
// OTP login (code from /dev/otp/last) → events on sale (the 2 seeded) → event → "Mua vé" → waiting page
// (the event's own waiting room switched on, ACTIVE) → admitted → /checkout/{slug} → 1 GA ticket, "Đặt vé" → POST /v1/me/orders 201 with the
// admission token. Payment and the result page: e2e/checkout.spec.ts.
import { randomUUID } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import {
  SEED_EVENT, action, bookOne, createSession, endLiveSessions, jwtPayload, lastOtp, openGate, signIn, waitForEdgeState, waitForState,
} from '../../waiting-page/e2e/helpers.js';
import { psql } from '../../../e2e/chaos/harness.js';

const MIN = 60_000;

/**
 * /signup (already on it): phone → dev code → the "Thông tin tài khoản" form. Returns the username. The page
 * then leaves for `next`.
 */
async function signUp(page: Page, phone: string, fullName: string): Promise<string> {
  const username = `u${randomUUID().replace(/-/g, '').slice(0, 12)}`;
  await page.getByLabel('Số điện thoại').fill(phone);
  await page.getByRole('button', { name: 'Tạo tài khoản' }).click();
  await page.getByRole('button', { name: 'Điền mã' }).click();
  await expect(page.getByRole('heading', { name: 'Thông tin tài khoản' })).toBeVisible();
  await page.locator('#acc-username').fill(username);
  await page.locator('#acc-password').fill('matkhau123');
  await page.locator('#acc-confirm').fill('matkhau123');
  await page.locator('#acc-full-name').fill(fullName);
  await page.getByRole('button', { name: 'Lưu và tiếp tục' }).click();
  return username;
}

test.describe.configure({ mode: 'serial' });

test.afterAll(async () => {
  await endLiveSessions();
});

test('buy flow: OTP login → events → event → Mua vé → waiting room → checkout → Đặt vé creates the order', async ({ page }) => {
  // the event's waiting room switched on, so "Mua vé" really goes through the queue
  await endLiveSessions();
  await openGate(SEED_EVENT);

  // 1. login: destination → code (fresh number each run: 1 code / 60 s per destination)
  const phone = `09${String(Math.floor(Math.random() * 1e8)).padStart(8, '0')}`;
  await page.goto('/login?next=%2Fevents');
  await expect(page.getByRole('heading', { name: 'Đăng nhập' })).toBeVisible();
  await page.getByRole('tab', { name: 'Số điện thoại' }).click();
  await page.getByLabel('Email hoặc số điện thoại').fill(phone);
  await page.getByRole('button', { name: 'Gửi mã' }).click();
  await expect(page.getByRole('heading', { name: 'Nhập mã xác thực' })).toBeVisible();
  const code = page.locator('#code');
  await expect(code).toHaveAttribute('autocomplete', 'one-time-code');
  await expect(page.locator('#resend')).toHaveText(/^Gửi lại sau \d+s$/);
  await expect(page.locator('#resend')).toBeDisabled();
  const otp = await lastOtp(phone);
  expect(otp.code).toMatch(/^\d{6}$/);
  // pasted with a space, as SMS apps format it: non-digits are dropped, then 6 digits submit by themselves
  await code.fill(`${otp.code.slice(0, 3)} ${otp.code.slice(3)}`);
  // a new account has no username / password yet: it still lands on `next` (the nav link finishes it later)
  await page.waitForURL((u) => u.pathname === '/events');

  // 2. events on sale: the 2 seeded (plus any an earlier e2e run published on this stack)
  await page.waitForURL((u) => u.pathname === '/events');
  const access = await page.evaluate(() => sessionStorage.getItem('dt_access'));
  expect(access).toBeTruthy();
  const sub = jwtPayload(access!).sub;
  const cards = page.locator('.event-card');
  // its card in the list (since GO-API-125 the hot / upcoming rails above link the same event too)
  const card = cards.filter({ has: page.getByRole('heading', { name: 'Đêm nhạc Mùa Hạ' }) });
  await expect(card).toHaveCount(1);
  await expect(card).toBeVisible();
  expect(await cards.count()).toBeGreaterThanOrEqual(2);

  // 3. event detail: shows and ticket types
  await card.click();
  await page.waitForURL('**/events/dem-nhac-mua-ha');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Đêm nhạc Mùa Hạ');
  await expect(page.locator('.tt li')).toHaveCount(2);
  await expect(page.locator('.tt li[data-code="VIP"]')).toContainText('1.500.000');
  const buy = page.getByRole('link', { name: 'Mua vé' });
  await expect(buy).toHaveAttribute('href', '/waiting?return=/checkout/dem-nhac-mua-ha&event=01900000-0000-7000-8000-000000000011');

  // 4. "Mua vé" → waiting room (signed in already: same tab token) → join → called → admitted
  const orders: { status: number; admission: string | undefined }[] = [];
  page.on('response', (r) => {
    if (r.request().method() === 'POST' && new URL(r.url()).pathname === '/v1/me/orders') {
      orders.push({ status: r.status(), admission: r.request().headers()['x-admission-token'] });
    }
  });
  await buy.click();
  await page.waitForURL((u) => u.pathname === '/waiting');
  await expect(page.locator('body')).toHaveAttribute('data-view', /^(JOIN|WAITING|OPENING|CALLED|ADMITTED)$/);
  if ((await page.locator('body').getAttribute('data-view')) === 'JOIN') await page.locator('#join').click();

  // 5. checkout: one "Vé thường" → "Đặt vé" creates the order with the admission token
  await page.waitForURL('**/checkout/dem-nhac-mua-ha', { timeout: 60_000 });
  await expect(page.locator('li[data-code="GA"] .tt-meta')).toContainText('500.000');
  expect(orders).toHaveLength(0);
  await bookOne(page);
  await expect(page.locator('body')).toHaveAttribute('data-result', '201');
  await expect(page.locator('#order-id')).toHaveText(/^[0-9a-f-]{36}$/);
  await expect(page.locator('#order-status')).toHaveText('CHỜ THANH TOÁN');
  await expect(page.locator('#event-title')).toHaveText('Đêm nhạc Mùa Hạ');
  expect(orders).toHaveLength(1);
  expect(orders[0]!.status).toBe(201);
  const claims = jwtPayload(orders[0]!.admission!);
  expect(claims.sub).toBe(sub); // the admission belongs to the OTP-logged-in customer
  expect(claims.qid).toBe(SEED_EVENT); // issued by the event's own queue
  // kept after the order (the hold budget lets it order again after a cancel)
  expect(await page.evaluate(() => sessionStorage.getItem('dt_wr_admission'))).toContain(orders[0]!.admission!);

  // a reload shows the same order and does not post again
  const shown = await page.locator('#order-id').textContent();
  await page.reload();
  await expect(page.locator('#order-id')).toHaveText(shown!);
  expect(orders).toHaveLength(1);

  // a new tab has no access token but the dt_rt cookie: the nav shows "Đăng xuất" after the silent refresh
  const tab = await page.context().newPage();
  await tab.goto('/events');
  await expect(tab.locator('#account')).toBeVisible(); // the account menu (Quản lý vé, Tài khoản, Đăng xuất)
  // logout clears this tab's purchase state (order memo, admission); holding an unpaid order, it asks first
  // (GO-API-143: "Huỷ giữ vé?" before the place question; "Huỷ giữ vé" cancels the order, then signs out)
  await page.locator('#account').click();
  await page.locator('#logout').click();
  await expect(page.locator('#hold-dialog')).toBeVisible();
  await expect(page.locator('#leave-dialog')).toBeHidden();
  await page.locator('#hold-release').click();
  await page.waitForURL((u) => u.pathname === '/events');
  expect(await page.evaluate(() => Object.keys(sessionStorage).filter((k) => k.startsWith('dt_order:') || k === 'dt_wr_admission' || k === 'dt_access'))).toEqual([]);
  await tab.close();
});

test('signed out: /checkout/{slug} → /login?next=; / → /events; unknown event → not found', async ({ page }) => {
  await page.goto('/checkout/dem-nhac-mua-ha');
  await page.waitForURL((u) => u.pathname === '/login' && u.searchParams.get('next') === '/checkout/dem-nhac-mua-ha');
  await page.goto('/');
  await page.waitForURL((u) => u.pathname === '/events');
  const r = await page.goto('/events/khong-ton-tai');
  expect(r?.status()).toBe(200); // CSR page; the 404 is the api's
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Không tìm thấy sự kiện');
});

test('signed out: "Mua vé" asks to sign in; signup (phone, dev OTP shown on the page, account form) → checkout', async ({ page }) => {
  await endLiveSessions(); // no waiting room: the waiting page passes straight through to checkout
  await page.goto('/events/dem-nhac-mua-ha');
  const buy = page.getByRole('link', { name: 'Đăng nhập để mua vé' });
  await expect(buy).toHaveAttribute('href', '/login?next=%2Fwaiting%3Freturn%3D%2Fcheckout%2Fdem-nhac-mua-ha%26event%3D01900000-0000-7000-8000-000000000011');
  await expect(page.locator('#buy-note')).toHaveText('Bạn cần đăng nhập hoặc tạo tài khoản trước khi mua vé.');
  await expect(page.locator('#signup-link')).toBeVisible();
  await buy.click();
  await page.waitForURL((u) => u.pathname === '/login');

  // login → "Đăng ký" keeps next
  await page.getByRole('link', { name: 'Chưa có tài khoản? Đăng ký' }).click();
  await page.waitForURL((u) => u.pathname === '/signup' && u.searchParams.get('next') === '/waiting?return=/checkout/dem-nhac-mua-ha&event=01900000-0000-7000-8000-000000000011');
  await expect(page.getByRole('heading', { name: 'Tạo tài khoản' })).toBeVisible();

  // the form takes a Vietnamese phone number only
  const phone = `09${String(Math.floor(Math.random() * 1e8)).padStart(8, '0')}`;
  await page.getByLabel('Số điện thoại').fill('binh@example.com');
  await page.getByRole('button', { name: 'Tạo tài khoản' }).click();
  await expect(page.locator('#dest-error')).toHaveText('Vui lòng nhập số điện thoại Việt Nam hợp lệ.');
  await page.getByLabel('Số điện thoại').fill(phone);
  await page.getByRole('button', { name: 'Tạo tài khoản' }).click();

  // dev/test: the code is shown on the page (devCode), the same one the log has
  await expect(page.getByRole('heading', { name: 'Nhập mã xác thực' })).toBeVisible();
  const otp = await lastOtp(phone);
  await expect(page.locator('#dev-otp')).toHaveText(new RegExp(`mã OTP của bạn là ${otp.code}`));
  await page.getByRole('button', { name: 'Điền mã' }).click();

  // then the "Thông tin tài khoản" form: its rules are checked before anything is sent
  await expect(page.getByRole('heading', { name: 'Thông tin tài khoản' })).toBeVisible();
  await page.getByRole('button', { name: 'Lưu và tiếp tục' }).click();
  await expect(page.locator('#acc-full-name-error')).toHaveText('Họ tên cần từ 2 đến 100 ký tự.');
  await page.locator('#acc-username').fill(`b${randomUUID().replace(/-/g, '').slice(0, 12)}`);
  await page.locator('#acc-password').fill('matkhau123');
  await page.locator('#acc-confirm').fill('matkhau123');
  await page.locator('#acc-full-name').fill('  Trần   Thị Bình ');
  await page.getByRole('button', { name: 'Lưu và tiếp tục' }).click();

  // signed in with the name stored, then on to checkout (no waiting room open)
  await page.waitForURL('**/checkout/dem-nhac-mua-ha', { timeout: 60_000 });
  const me = await page.evaluate(async () => {
    const r = await fetch('/v1/me', { headers: { authorization: `Bearer ${sessionStorage.getItem('dt_access')}` } });
    return r.json();
  });
  expect(me.fullName).toBe('Trần Thị Bình');
  expect(me.phoneVerified).toBe(true);
  expect(me.profileComplete).toBe(true);
});

test('time to buy: the admission lapses on the checkout → back to the event page with a note, never auto-requeued', async ({ page }) => {
  test.setTimeout(4 * MIN);
  await endLiveSessions();
  await openGate(SEED_EVENT, { admissionTtlS: 60 }); // the event's waiting room, 1 minute to buy

  // signed up (dev OTP on the page), then "Mua vé" → queue → admitted → checkout
  const phone = `09${String(Math.floor(Math.random() * 1e8)).padStart(8, '0')}`;
  await page.goto(`/signup?next=${encodeURIComponent(`/waiting?return=/checkout/dem-nhac-mua-ha&event=${SEED_EVENT}`)}`);
  await signUp(page, phone, 'Khách Hết Giờ');
  await page.waitForURL((u) => u.pathname === '/waiting');
  const inCheckout = (u: URL) => u.pathname === '/checkout/dem-nhac-mua-ha';
  await joinIfAsked(page);
  const firstSeq = Number(await page.locator('body').getAttribute('data-seq')) || 0;
  await page.waitForURL(inCheckout, { timeout: 60_000 });

  // the time left shows while choosing (60 s admission), turns to a warning within the last minute
  const timer = page.locator('#adm-timer');
  await expect(timer).toBeVisible();
  await expect(page.locator('#adm-left')).toHaveText(/^0[01]:\d\d$/);
  await expect(timer).toHaveClass(/warn/);

  // at zero: back to the event page, told why (the flag leaves the URL); the old admission is gone
  await page.waitForURL((u) => u.pathname === '/events/dem-nhac-mua-ha', { timeout: 90_000 });
  await expect(page.locator('#buy-note')).toContainText('Hết thời gian mua vé');
  expect(new URL(page.url()).searchParams.get('expired')).toBeNull();
  expect(await page.evaluate(() => sessionStorage.getItem('dt_wr_admission'))).toBeNull();
  // never back in the queue by itself: stays on the event page; "Mua vé" queues again with a new number
  await page.waitForTimeout(3_000);
  expect(new URL(page.url()).pathname).toBe('/events/dem-nhac-mua-ha');
  await page.locator('#buy').click();
  await page.waitForURL((u) => u.pathname === '/waiting');
  // the used-up turn shows "Vào lại hàng chờ" (EXPIRED view) or a plain "Vào hàng chờ" (JOIN): the buyer presses it
  await expect(page.locator('body')).toHaveAttribute('data-view', /^(JOIN|EXPIRED)$/, { timeout: 30_000 });
  await page.locator('#join').click();
  await expect.poll(async () => Number(await page.locator('body').getAttribute('data-seq')) || 0, { timeout: 30_000 })
    .toBeGreaterThan(firstSeq);
  await page.waitForURL(inCheckout, { timeout: 60_000 });
  await expect(timer).toBeVisible();
  await endLiveSessions();
});

test('waiting room keeps the sign-in: a new tab (cookie only) or a lapsed token is renewed, never sent to /login', async ({ page, context }) => {
  await endLiveSessions();
  const now = Date.now();
  const s = await createSession({ prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 200 });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await waitForEdgeState('PREQUEUE', s.epoch);
  const phone = `09${String(Math.floor(Math.random() * 1e8)).padStart(8, '0')}`;
  await page.goto('/signup?next=%2Fevents');
  await signUp(page, phone, 'Khách Chờ Lâu');
  await page.waitForURL((u) => u.pathname === '/events');

  // a new tab has the dt_rt cookie but no access token in its sessionStorage
  const tab = await context.newPage();
  const toLogin: string[] = [];
  tab.on('framenavigated', (f) => { if (f === tab.mainFrame() && new URL(f.url()).pathname === '/login') toLogin.push(f.url()); });
  await tab.goto('/waiting?return=/checkout/dem-nhac-mua-ha');
  await expect(tab.locator('body')).toHaveAttribute('data-view', 'PREQUEUE', { timeout: 30_000 });
  // the page shows PREQUEUE from the (unauthenticated) status first and renews the token right after, on its first
  // render (bootstrap → /wr/v1/me → the cookie refresh): wait for that renewal, do not read the storage before it
  await expect.poll(() => tab.evaluate(() => sessionStorage.getItem('dt_access')), { timeout: 10_000 }).toBeTruthy();
  // the token lapses (here: replaced by an unusable one) → the next call is renewed, the page stays
  await tab.evaluate(() => sessionStorage.setItem('dt_access', 'eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ4IiwiZXhwIjoxfQ.x'));
  await tab.reload();
  await expect(tab.locator('body')).toHaveAttribute('data-view', 'PREQUEUE', { timeout: 30_000 });
  expect(toLogin).toEqual([]);
  await tab.close();
  await endLiveSessions();
});

test('VI / EN: Vietnamese by default even in an English browser; the choice sticks from page to page', async ({ browser }) => {
  const ctx = await browser.newContext({ locale: 'en-US' });
  const page = await ctx.newPage();
  await page.goto('/events');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Sự kiện đang mở bán');
  await expect(page.locator('html')).toHaveAttribute('lang', 'vi');
  await expect(page.locator('#lang-switch')).toHaveAttribute('aria-label', 'Ngôn ngữ: Tiếng Việt');
  await page.locator('#lang-switch').click(); // the flag opens the language menu
  await page.getByRole('menuitemradio', { name: 'English' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Events on sale');
  await expect(page.locator('#lang-switch')).toHaveAttribute('aria-label', 'Language: English');
  await page.goto('/events/dem-nhac-mua-ha');
  await expect(page.locator('#lang-switch')).toHaveAttribute('aria-label', 'Language: English'); // still English on the next page
  await page.goto('/login');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Sign in');
  await page.locator('#lang-switch').click();
  await page.getByRole('menuitemradio', { name: 'Tiếng Việt' }).click(); // back to Vietnamese
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Đăng nhập');
  await ctx.close();
});

test('leaving the checkout gives the place back: maxActive 1, A leaves (confirmed) → B is let in within seconds', async ({ browser }) => {
  test.setTimeout(3 * MIN);
  await endLiveSessions();
  // orders earlier tests left PENDING_PAYMENT (admitted by sessions that have ended) count as carried buyers in
  // the new session and would fill its one place: let their holds lapse now (the sweeper expires them properly)
  await psql(`UPDATE commerce.hold SET expires_at = now() - interval '1 second' WHERE status = 'ACTIVE'
    AND order_id IN (SELECT id FROM commerce.orders WHERE event_id = '${SEED_EVENT}' AND status = 'PENDING_PAYMENT')`);
  // the queue counts them from its own projection (plan services-split Task 13: order.created's hold expiry, kept
  // until order.expired arrives), so lapse them there too
  await psql(`UPDATE waitingroom.carried_order SET expires_at = now() - interval '1 second'
    WHERE event_id = '${SEED_EVENT}' AND status = 'PENDING_PAYMENT'`, 'waitingroom');
  await openGate(SEED_EVENT, { maxActive: 1 }); // the event's waiting room: one buyer at a time
  const inCheckout = (u: URL) => u.pathname === '/checkout/dem-nhac-mua-ha';
  const ctxA = await browser.newContext();
  const ctxB = await browser.newContext();
  try {
    // A is let in and takes the only checkout place
    const a = await ctxA.newPage();
    await signIn(a, randomUUID());
    await a.goto(`/waiting?return=/checkout/dem-nhac-mua-ha&event=${SEED_EVENT}`);
    await joinIfAsked(a);
    await a.waitForURL(inCheckout, { timeout: 60_000 });
    await expect(a.locator('body')).toHaveAttribute('data-step', 'PICK');
    await expect(a.locator('#leave')).toBeVisible();

    // B queues behind and is not called while A holds the place
    const b = await ctxB.newPage();
    await signIn(b, randomUUID());
    await b.goto(`/waiting?return=/checkout/dem-nhac-mua-ha&event=${SEED_EVENT}`);
    await joinIfAsked(b);
    await b.waitForTimeout(4_000);
    expect(inCheckout(new URL(b.url()))).toBe(false);

    // "Ở lại" keeps A on the page; "Rời trang" gives the place back
    await a.locator('#leave').click();
    await expect(a.locator('#leave-dialog')).toBeVisible();
    await expect(a.locator('#leave-ask')).toHaveText('Rời trang mua vé? Bạn sẽ mất lượt mua và người tiếp theo trong hàng chờ sẽ được vào.');
    await a.locator('#leave-stay').click();
    await expect(a.locator('#leave-dialog')).toBeHidden();
    expect(inCheckout(new URL(a.url()))).toBe(true);
    const released = a.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/wr/v1/release');
    await a.locator('#leave').click();
    await a.locator('#leave-go').click();
    const left = Date.now();
    expect((await released).status()).toBe(204);
    await a.waitForURL((u) => u.pathname === '/events');
    expect(await a.evaluate(() => sessionStorage.getItem('dt_wr_admission'))).toBeNull();

    // the controller calls B on its next tick (1 s); B's page sees it on its next status poll (3 s, ±10 %) through
    // the edge's 1 s status cache, then redeems and opens the checkout: ~4–7 s, never the admission's 15 min
    await b.waitForURL(inCheckout, { timeout: 8_000 });
    expect(Date.now() - left).toBeLessThan(8_000);
  } finally {
    await ctxA.close();
    await ctxB.close();
  }
});

/** On the waiting page: once it has settled, join when it asks to; then our number is on the body. */
async function joinIfAsked(page: import('@playwright/test').Page): Promise<void> {
  await expect(page.locator('body')).toHaveAttribute('data-view', /^(JOIN|WAITING|OPENING|CALLED|ADMITTED)$/, { timeout: 30_000 });
  if ((await page.locator('body').getAttribute('data-view')) === 'JOIN') await page.locator('#join').click();
  await expect(page.locator('body')).toHaveAttribute('data-seq', /^\d+$/, { timeout: 30_000 });
}

