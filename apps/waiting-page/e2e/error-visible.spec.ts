// An error of the waiting page is seen also when its line is not on screen (GO-API-130, src/error-visible.ts).
// Every /wr/v1 call is answered here (page.route): no waiting-room session is opened, read or changed.
import { expect, test } from '@playwright/test';

const json = (status: number, body: unknown, headers: Record<string, string> = {}) => ({ status, contentType: 'application/json', headers, body: JSON.stringify(body) });

test.use({ viewport: { width: 375, height: 667 }, hasTouch: true, isMobile: true });

test('join refused (503, Retry-After) while only the top 300 px of the screen show: the bar says it there, counting down', async ({ page }) => {
  await page.addInitScript(() => {
    // a signed-in tab (the token is only read here: every call it would authorize is intercepted)
    const b64 = (o: unknown) => btoa(JSON.stringify(o)).replace(/=+$/, '');
    sessionStorage.setItem('dt_access', `${b64({ alg: 'none' })}.${b64({ sub: '01900000-0000-7000-8000-0000000e2e99', exp: Math.floor(Date.now() / 1000) + 3600 })}.x`);
    // desktop Chromium has no soft keyboard: the visual viewport is the upper 300 px of the screen
    const vv = new EventTarget();
    Object.assign(vv, { offsetLeft: 0, offsetTop: 0, pageLeft: 0, pageTop: 0, scale: 1 });
    Object.defineProperty(vv, 'width', { get: () => document.documentElement.clientWidth });
    Object.defineProperty(vv, 'height', { get: () => 300 });
    Object.defineProperty(window, 'visualViewport', { get: () => vv });
  });
  const events = Array.from({ length: 14 }, (_, i) => ({ eventId: `01900000-0000-7000-8000-0000000e2f${String(i).padStart(2, '0')}`, slug: `su-kien-${i}`, title: `Sự kiện thử ${i + 1}`, status: 'AVAILABLE' }));
  await page.route('**/wr/v1/status*', (r) => r.fulfill(json(200, {
    qid: 'main', ep: 1, gen: 1, state: 'ACTIVE', hardPause: false, serving: 120, issued: 480, advancePerSec: 2, opensAt: null, redeemWindowSec: 120,
    message: { vi: null, en: null }, events, updatedAt: new Date().toISOString(),
  })));
  await page.route('**/wr/v1/me*', (r) => r.fulfill(json(404, { error: { code: 'WR_TICKET_EXPIRED', details: { reason: 'NO_ENTRY' } } })));
  await page.route('**/wr/v1/join*', (r) => r.fulfill(json(503, { error: { code: 'SERVICE_UNAVAILABLE', details: {} } }, { 'retry-after': '25' })));
  await page.route('**/v1/auth/refresh', (r) => r.fulfill(json(401, { error: { code: 'UNAUTHENTICATED' } })));

  await page.goto('/waiting?return=%2Fevents');
  const join = page.locator('#join');
  await expect(join).toBeVisible();
  await page.evaluate(() => { window.scrollTo(0, 0); document.querySelector<HTMLElement>('#join')!.click(); });

  const error = page.locator('#error');
  await expect(error).toContainText('Hệ thống đang quá tải');
  const barText = page.locator('.error-bar:not([hidden]) .error-bar-text');
  await expect(barText).toContainText('Hệ thống đang quá tải');
  // inside the 300 px that show, on top
  const box = await page.evaluate(() => {
    const t = document.querySelector('.error-bar-text')!;
    const r = t.getBoundingClientRect();
    const top = document.elementFromPoint((r.left + r.right) / 2, (r.top + r.bottom) / 2);
    return { top: r.top, bottom: r.bottom, onTop: !!top?.closest('.error-bar') };
  });
  expect(box.top).toBeGreaterThanOrEqual(0);
  expect(box.bottom).toBeLessThanOrEqual(300);
  expect(box.onTop).toBe(true);
  // announced once (the page's own line), and the wait counts down in the bar with it
  await expect(error).toHaveAttribute('role', 'alert');
  await expect(barText).toHaveAttribute('aria-hidden', 'true');
  await expect(page.locator('.error-bar [role="alert"]')).toHaveCount(0);
  const first = await barText.textContent();
  await expect.poll(async () => (await barText.textContent()) !== first, { timeout: 5_000 }).toBe(true);
  expect(await barText.textContent()).toBe(await error.textContent());
  await expect(page.locator('.error-bar')).toHaveCount(1);
});
