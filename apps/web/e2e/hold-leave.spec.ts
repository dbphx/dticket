// "Huỷ giữ vé?" (GO-API-143): leaving the checkout while an order still holds tickets asks first. Every api call
// of these tests is answered here (page.route): no event, order or session of the stack is read or written; only
// the pages themselves come from the stack (rebuild the web image to test a change).
import { expect, test, type Page, type Request } from '@playwright/test';

const SLUG = 'e2e-hold-leave';
const SHOW = '01900000-0000-7000-8000-0000000e3e01';
const TT = '01900000-0000-7000-8000-0000000e3e02';
const ORDER = 'DT-E2E-HOLD';
const EVENT = {
  id: '01900000-0000-7000-8000-0000000e3e00', slug: SLUG, title: 'Đêm thử giữ vé', status: 'ON_SALE',
  shows: [{ id: SHOW, name: null, startsAt: '2030-01-01T13:00:00Z', venueName: 'Nhà hát Thử',
    ticketTypes: [{ id: TT, code: 'GA', name: 'Vé thường', mode: 'GA', onSale: true, price: 100_000, available: 50 }] }],
};
const json = (status: number, body: unknown) => ({ status, contentType: 'application/json', body: JSON.stringify(body) });
const order = (status = 'PENDING_PAYMENT') => ({
  orderId: ORDER, status, showId: SHOW, eventSlug: SLUG,
  items: [{ ticketTypeId: TT, name: 'Vé thường', unitPrice: '100000' }], pricing: { total: '100000' },
  expiresAt: new Date(Date.now() + 600_000).toISOString(), payments: [], buyerEmail: 'thu@example.com',
});

async function toOrder(page: Page, cancels: Request[]): Promise<void> {
  await page.addInitScript(() => sessionStorage.setItem('dt_access', 'e2e.e30.x'));
  await page.route(`**/v1/events/${SLUG}`, (r) => r.fulfill(json(200, EVENT)));
  await page.route(/\/v1\/events(\?.*)?$/, (r) => r.fulfill(json(200, { items: [], nextCursor: null })));
  await page.route('**/v1/me', (r) => r.fulfill(json(200, { id: '01900000-0000-7000-8000-0000000e3e99', fullName: 'Người Thử', username: 'nguoithu', phone: null, email: 'thu@example.com', profileComplete: true })));
  await page.route('**/v1/me/orders', (r) => (r.request().method() === 'POST' ? r.fulfill(json(201, order())) : r.fallback()));
  await page.route(`**/v1/me/orders/${ORDER}`, (r) => r.fulfill(json(200, order())));
  await page.route(`**/v1/me/orders/${ORDER}/cancel`, (r) => { cancels.push(r.request()); return r.fulfill(json(200, order('CANCELLED'))); });
  await page.goto('/events');
  await page.goto(`/checkout/${SLUG}`);
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
  await page.locator('#ga .more').first().click();
  await page.locator('#place').click();
  await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
}

test('a site link asks "Huỷ giữ vé?"; "Ở lại" stays, "Huỷ giữ vé và rời trang" cancels once, then goes', async ({ page }) => {
  const cancels: Request[] = [];
  await toOrder(page, cancels);
  const dialog = page.locator('#hold-dialog');
  await page.locator('a.logo').click();
  await expect(dialog).toBeVisible();
  await expect(page.locator('#hold-title')).toHaveText('Huỷ giữ vé?');
  await expect(page.locator('#hold-ask')).toContainText('Vé còn được giữ cho bạn');
  await page.keyboard.press('Escape');
  await expect(dialog).toBeHidden();
  await expect(page).toHaveURL(new RegExp(`/checkout/${SLUG}$`));
  await page.locator('a.logo').click();
  await page.locator('#hold-release').click();
  await page.waitForURL('**/events');
  expect(cancels).toHaveLength(1);
  expect(cancels[0]!.headers()['idempotency-key']).toBeTruthy();
});

test('the browser\'s Back asks too; "Giữ vé, rời trang" goes back without cancelling', async ({ page }) => {
  const cancels: Request[] = [];
  await toOrder(page, cancels);
  await page.goBack();
  await expect(page.locator('#hold-dialog')).toBeVisible();
  await page.locator('#hold-keep').click();
  await page.waitForURL('**/events');
  expect(cancels).toHaveLength(0);
  // Forward to the checkout again (from the bfcache or loaded again): the order shows and leaving asks again
  await page.goForward();
  await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
  await expect(page.locator('#pay')).toBeEnabled();
  await page.locator('a.logo').click();
  await expect(page.locator('#hold-dialog')).toBeVisible();
});

test('closing the tab gets the browser\'s own prompt, and nothing is cancelled', async ({ page }) => {
  const cancels: Request[] = [];
  await toOrder(page, cancels);
  const asked = new Promise<string>((resolve) => page.once('dialog', (d) => { resolve(d.type()); void d.dismiss(); }));
  await page.close({ runBeforeUnload: true });
  expect(await asked).toBe('beforeunload');
  expect(cancels).toHaveLength(0);
});
