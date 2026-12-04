// Errors are seen also when their place is scrolled away (GO-API-130, src/error-visible.ts). Every api call of
// these tests is answered here (page.route): no event, order or session of the stack is read or written, and no
// payment method matters. Only the pages themselves come from the stack.
import { expect, test, type Page } from '@playwright/test';

const SLUG = 'e2e-error-visible';
const SHOW = '01900000-0000-7000-8000-0000000e2e01';
const EVENT = {
  id: '01900000-0000-7000-8000-0000000e2e00', slug: SLUG, title: 'Đêm thử lỗi', status: 'ON_SALE',
  shows: [{
    id: SHOW, name: null, startsAt: '2030-01-01T13:00:00Z', venueName: 'Nhà hát Thử',
    // many ticket types: the page is several screens long, the error line is under all of them
    ticketTypes: Array.from({ length: 14 }, (_, i) => ({
      id: `01900000-0000-7000-8000-0000000e2f${String(i).padStart(2, '0')}`, code: `T${i}`, name: `Hạng ${i + 1}`, mode: 'GA', onSale: true, price: 100_000 * (i + 1), available: 50,
    })),
  }],
};
const json = (status: number, body: unknown) => ({ status, contentType: 'application/json', body: JSON.stringify(body) });

test.use({ viewport: { width: 375, height: 667 }, hasTouch: true, isMobile: true });

async function openCheckout(page: Page): Promise<void> {
  await page.addInitScript(() => sessionStorage.setItem('dt_access', 'e2e.e30.x'));
  await page.route(`**/v1/events/${SLUG}`, (r) => r.fulfill(json(200, EVENT)));
  await page.route('**/v1/me', (r) => r.fulfill(json(200, { id: '01900000-0000-7000-8000-0000000e2e99', fullName: 'Người Thử', username: 'nguoithu', phone: null, email: 'thu@example.com', profileComplete: true })));
  await page.goto(`/checkout/${SLUG}`);
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
  await expect(page.locator('#ga li')).toHaveCount(14);
}

/** Inside the viewport, and the top element at its centre. */
async function seen(page: Page, selector: string): Promise<boolean> {
  return page.evaluate((selector) => {
    const el = document.querySelector(selector);
    if (!el || el.getClientRects().length === 0) return false;
    const r = el.getBoundingClientRect();
    if (r.top < 0 || r.bottom > window.innerHeight || r.left < 0 || r.right > document.documentElement.clientWidth) return false;
    const top = document.elementFromPoint((r.left + r.right) / 2, (r.top + r.bottom) / 2);
    return !!top && (top === el || el.contains(top));
  }, selector);
}

const bar = (page: Page) => page.locator('.error-bar:not([hidden])');

test('checkout: "Đặt vé" pressed at the top of a long page, the refusal is brought into view', async ({ page }) => {
  await page.route('**/v1/me/orders', (r) => (r.request().method() === 'POST' ? r.fulfill(json(409, { error: { code: 'SOLD_OUT', details: {} } })) : r.fallback()));
  await openCheckout(page);
  await page.locator('#ga .more').first().click();
  await page.evaluate(() => window.scrollTo(0, 0));
  expect(await seen(page, '#place')).toBe(true); // the sticky bar: pressed from the top of the page
  await page.locator('#place').click();
  await expect(page.locator('body')).toHaveAttribute('data-result', 'SOLD_OUT');
  await expect(page.locator('#error')).toHaveText('Loại vé này đã bán hết.');
  await expect.poll(() => seen(page, '#error')).toBe(true);
  await expect(bar(page)).toHaveCount(0);
  await expect(page.locator('#error')).toHaveAttribute('role', 'alert');
});

test('checkout: an error that comes by itself does not move the page, the bar shows it above "Đặt vé"', async ({ page }) => {
  await openCheckout(page);
  await page.evaluate(() => window.scrollTo(0, 0));
  // what the checkout's own background refresh does when it has something to say (nothing was pressed for it)
  await page.evaluate(() => { const e = document.querySelector<HTMLElement>('#error')!; e.textContent = 'Mất kết nối. Kiểm tra mạng rồi thử lại.'; e.hidden = false; });
  await expect(bar(page)).toHaveCount(1);
  await expect(page.locator('.error-bar-text')).toHaveText('Mất kết nối. Kiểm tra mạng rồi thử lại.');
  expect(await page.evaluate(() => window.scrollY)).toBe(0);
  expect(await seen(page, '.error-bar-text')).toBe(true);
  expect(await seen(page, '#place')).toBe(true); // not covered
  // announced once: the inline line is the alert, the bar's copy is hidden from assistive technology
  await expect(page.locator('.error-bar-text')).toHaveAttribute('aria-hidden', 'true');
  await expect(page.locator('.error-bar [role="alert"]')).toHaveCount(0);
  await expect(page.locator('.error-bar')).toHaveCount(1);
  // cleared by the page: the bar goes
  await page.evaluate(() => { document.querySelector<HTMLElement>('#error')!.hidden = true; });
  await expect(bar(page)).toHaveCount(0);
});

test('a cancelled request (AbortError) shows nothing; a failure nobody caught shows the bar, without a made-up reference', async ({ page }) => {
  await openCheckout(page);
  await page.evaluate(() => { void Promise.reject(new DOMException('aborted', 'AbortError')); });
  await page.waitForTimeout(300);
  await expect(bar(page)).toHaveCount(0);
  await page.evaluate(() => { void Promise.reject(new TypeError('Failed to fetch')); });
  await expect(page.locator('.error-bar [role="alert"]')).toHaveText('Đã có lỗi xảy ra. Vui lòng thử lại.');
  await page.getByRole('button', { name: 'Đóng thông báo lỗi' }).click();
  await expect(bar(page)).toHaveCount(0);
});
