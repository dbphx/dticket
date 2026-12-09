import { randomUUID } from 'node:crypto';
import { expect, test, type APIRequestContext, type Browser, type Page } from '@playwright/test';
import { createSaleEvent, type SaleEvent } from '../../../e2e/checkout-fixtures.js';
import { EDGE_URL, bookOne, endLiveSessions, jwtPayload, signIn as buyerSignIn, waitForEdgeState } from '../../waiting-page/e2e/helpers.js';

// The event page's "Phòng chờ" tab (GO-API-75): one switch "Phòng chờ: Đang bật / Đang tắt" in front of the event.
// ON: every buyer of the event queues in the event's own waiting room; OFF: buyers go straight to the checkout,
// and those still queued are sent on at once. Runs against `pnpm full:up` (createSaleEvent seeds a venue through
// psql in the compose project). The tests end every live session first and at the end.
const STAFF = '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc"

test.describe.configure({ mode: 'serial' });
test.beforeAll(async () => { await endLiveSessions(); });
test.afterAll(async () => { await endLiveSessions(); });

async function newDraft(request: APIRequestContext): Promise<{ id: string }> {
  const slug = `e2e-phong-cho-${Date.now()}`;
  const r = await request.post('/v1/admin/events', {
    headers: { 'x-dev-staff': STAFF }, data: { slug, title: `E2E phòng chờ ${slug.slice(-6)}`, categoryId: CATEGORY, organizerName: 'dticket e2e' },
  });
  expect(r.ok(), await r.text()).toBe(true);
  return (await r.json()) as { id: string };
}

async function staffSignIn(page: Page): Promise<void> {
  page.on('dialog', (d) => { throw new Error(`unexpected window dialog: ${d.message()}`); }); // confirms are in the page
  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
}

/** Flips the switch and confirms in the page. */
async function flip(page: Page, ask: string, go: string): Promise<void> {
  await page.getByRole('switch').click();
  const box = page.locator('[data-warn="gate"]');
  await expect(box).toContainText(ask);
  await box.getByRole('button', { name: go }).click();
}

/** A signed-in buyer in their own browser context on the event page, pressing "Mua vé". */
async function buyerOnEvent(browser: Browser, e: SaleEvent): Promise<Page> {
  const page = await (await browser.newContext({ locale: 'vi-VN', baseURL: EDGE_URL })).newPage();
  await buyerSignIn(page, randomUUID());
  await page.goto(`/events/${e.slug}`);
  await page.getByRole('link', { name: 'Mua vé' }).click();
  return page;
}

/** On the waiting page: join when asked; resolves once the buyer holds a number (or already left for the checkout). */
async function joinIfAsked(page: Page, e: SaleEvent): Promise<void> {
  await expect.poll(async () => {
    if (new URL(page.url()).pathname === `/checkout/${e.slug}`) return 'checkout';
    const view = await page.locator('body').getAttribute('data-view').catch(() => null);
    // bounded: the button stays disabled on the JOIN view while the Turnstile step runs (GO-API-132)
    if (view === 'JOIN') await page.locator('#join').click({ timeout: 1_000 }).catch(() => {});
    const seq = await page.locator('body').getAttribute('data-seq').catch(() => null);
    return seq && /^\d+$/.test(seq) ? 'queued' : view ?? 'loading';
  }, { timeout: 30_000, intervals: [300] }).toMatch(/^(queued|checkout)$/);
}

/** The page's flash message (#flash). Since GO-API-136 the Phòng chờ tab has a second status region, the queue's status line. */
const flashStatus = (page: Page) => page.locator('#flash').getByRole('status');

test('switch on (confirm) → a buyer queues and buys; switch off → the queued buyer and a new one go straight to the checkout and buy',
  async ({ page, browser }) => {
    test.setTimeout(4 * 60_000);
    const ev = await createSaleEvent({ ga: { capacity: 20 }, slugPrefix: 'e2e-gate' });
    await staffSignIn(page);
    await page.goto(`/backoffice/#/events/${ev.eventId}?tab=waiting`);

    // OFF: the switch says so; nothing else to set
    const sw = page.getByRole('switch');
    await expect(sw).toHaveText('Phòng chờ: Đang tắt');
    await expect(sw).toHaveAttribute('aria-checked', 'false');
    await expect(page.getByRole('form', { name: 'Cài đặt phòng chờ' })).toHaveCount(0);

    // "Thôi" changes nothing; "Bật phòng chờ" switches it on
    await sw.click();
    await page.locator('[data-warn="gate"]').getByRole('button', { name: 'Thôi' }).click();
    await expect(sw).toHaveAttribute('aria-checked', 'false');
    await flip(page, 'Bật phòng chờ? Mọi khách mua vé sự kiện này phải xếp hàng.', 'Bật phòng chờ');
    await expect(flashStatus(page)).toContainText('Đã bật phòng chờ');
    await expect(page.getByRole('switch')).toHaveText('Phòng chờ: Đang bật');
    await expect(page.getByRole('switch')).toHaveAttribute('aria-checked', 'true');

    // one buyer at a time, so the next one has to wait
    const form = page.getByRole('form', { name: 'Cài đặt phòng chờ' });
    await form.getByLabel('Số người mua cùng lúc').fill('1');
    await form.getByLabel('Thời gian được mua (phút)').fill('10');
    await form.getByRole('button', { name: 'Lưu cài đặt' }).click();
    await expect(flashStatus(page)).toContainText('Đã lưu cài đặt phòng chờ');
    await expect(page.getByRole('form', { name: 'Cài đặt phòng chờ' }).getByLabel('Số người mua cùng lúc')).toHaveValue('1');
    await waitForEdgeState('ACTIVE', undefined, 30_000, { event: ev.eventId, qid: ev.eventId });

    // buyer A: the event page's "Mua vé" → the waiting room → admitted by the event's queue → buys
    const a = await buyerOnEvent(browser, ev);
    await a.waitForURL((u) => u.pathname === '/waiting', { timeout: 15_000 });
    await joinIfAsked(a, ev);
    await a.waitForURL(`**/checkout/${ev.slug}`, { timeout: 60_000 });
    const admA = await a.evaluate(() => (JSON.parse(sessionStorage.getItem('dt_wr_admission') ?? 'null') as { admission?: string } | null)?.admission ?? null);
    expect(jwtPayload(admA!).qid).toBe(ev.eventId);
    await bookOne(a);
    await expect(a.locator('body')).toHaveAttribute('data-result', '201', { timeout: 15_000 });

    // buyer Q queues behind A (A holds the only place: Q waits, or is called but finds the checkout full); the
    // tab's numbers follow within a few polls (3 s)
    const qb = await buyerOnEvent(browser, ev);
    await qb.waitForURL((u) => u.pathname === '/waiting', { timeout: 15_000 });
    await joinIfAsked(qb, ev);
    await qb.waitForTimeout(3_000);
    expect(qb.url()).toContain('/waiting');
    await expect(page.locator('[data-live="buying"]')).toContainText('Đang mua: 1 / 1', { timeout: 15_000 });
    await expect(page.locator('[data-live="waiting"]')).toContainText(/Đang chờ: \d+/);
    await expect(page.locator('[data-live="split"]')).toHaveText('qua phòng chờ: 1 · vào trước khi bật: 0');

    // switch off: Q is told and sent to the checkout, where the order needs no admission
    await flip(page, 'Tắt phòng chờ? Khách vào thẳng trang mua vé; người đang xếp hàng được vào mua ngay.', 'Tắt phòng chờ');
    await expect(flashStatus(page)).toContainText('Đã tắt phòng chờ');
    await expect(page.getByRole('switch')).toHaveText('Phòng chờ: Đang tắt');
    await expect(qb.locator('#headline')).toHaveText('Phòng chờ đã tắt — bạn có thể mua ngay.', { timeout: 15_000 });
    await qb.waitForURL(`**/checkout/${ev.slug}`, { timeout: 15_000 });
    await bookOne(qb);
    await expect(qb.locator('body')).toHaveAttribute('data-result', '201', { timeout: 15_000 });

    // buyer B after the switch-off: "Mua vé" goes straight through to the checkout and buys
    const b = await buyerOnEvent(browser, ev);
    await b.waitForURL(`**/checkout/${ev.slug}`, { timeout: 15_000 });
    await bookOne(b);
    await expect(b.locator('body')).toHaveAttribute('data-result', '201', { timeout: 15_000 });

    // Tổng quan says it is off
    await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Tổng quan', exact: true }).click();
    await expect(page.locator('[data-wr-overview]')).toHaveAttribute('data-wr-overview', 'OFF');
    await expect(page.locator('[data-wr-overview] h3')).toHaveText('Phòng chờ: Đang tắt');
    for (const p of [a, qb, b]) await p.context().close();
  });

test('a draft event cannot switch its waiting room on: the page says why', async ({ page, request }) => {
  const ev = await newDraft(request);
  await staffSignIn(page);
  await page.goto(`/backoffice/#/events/${ev.id}?tab=waiting`);
  // a just-created event reaches the waiting room's projection by event (catalog relay → Kafka, ~0.5 s); before that
  // the switch answers 503 EVENT_STATE_PENDING ("thử lại sau vài giây", GO-API-91): retried as the page asks
  const flash = page.locator('#flash');
  await expect(async () => {
    await flip(page, 'Bật phòng chờ?', 'Bật phòng chờ');
    await expect(flash).not.toHaveText('', { timeout: 5_000 });
    await expect(flash).not.toContainText('Sự kiện vừa cập nhật', { timeout: 1 });
  }).toPass({ timeout: 20_000, intervals: [1_000] });
  await expect(flash).toContainText('Sự kiện phải được xuất bản hoặc đang bán để bật phòng chờ.');
  await expect(page.getByRole('switch')).toHaveAttribute('aria-checked', 'false');
  await request.post(`/v1/admin/events/${ev.id}/cancel`, { headers: { 'x-dev-staff': STAFF }, data: { reason: 'e2e dọn dẹp' } });
});
