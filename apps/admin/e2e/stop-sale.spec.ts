import { expect, test } from '@playwright/test';
import { createSaleEvent } from '../../../e2e/checkout-fixtures.js';
import { EDGE_URL } from '../../waiting-page/e2e/helpers.js';

// "Ngừng bán (hết vé)" on the event page header (POST /v1/admin/events/{id}/stop-sale): the in-page confirm,
// SOLD_OUT with "Đã ngừng bán lúc …" on Tổng quan, the buyer page shows "Hết vé" (disabled); "Mở bán lại"
// puts it back on sale. Needs `pnpm full:up` (the fixture adds a venue over psql).
const EDGE = process.env.E2E_EDGE_URL ?? EDGE_URL;

test('stop the sale → the public page shows Hết vé → resume', async ({ page, context }) => {
  const ev = await createSaleEvent({ ga: { capacity: 50 }, slugPrefix: 'e2e-stop-sale' });
  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
  await expect(page.getByRole('heading', { name: 'Sự kiện của tôi' })).toBeVisible();
  page.on('dialog', (d) => { throw new Error(`no window dialogs: ${d.message()}`); });

  await page.goto(`/backoffice/#/events/${ev.eventId}`);
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'ON_SALE');
  await expect(page.getByRole('button', { name: 'Mở bán lại' })).toHaveCount(0);

  // asks in the page first; "Thôi" changes nothing
  await page.getByRole('button', { name: 'Ngừng bán (hết vé)' }).click();
  const warn = page.locator('[data-warn="stop-sale"]');
  await expect(warn).toContainText('Ngừng bán sự kiện này? Khách sẽ không đặt được vé mới; đơn đang chờ thanh toán vẫn thanh toán được.');
  await warn.getByRole('button', { name: 'Thôi' }).click();
  await expect(warn).toHaveCount(0);
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'ON_SALE');

  await page.getByRole('button', { name: 'Ngừng bán (hết vé)' }).click();
  await warn.getByRole('button', { name: 'Ngừng bán' }).click();
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'SOLD_OUT');
  await expect(page.locator('[data-fact="sale-stopped"]')).toContainText('Đã ngừng bán lúc');
  await expect(page.getByRole('button', { name: 'Mở bán lại' })).toBeVisible();

  // the buyer page: "Hết vé", not a link
  const buyer = await context.newPage();
  await buyer.goto(`${EDGE}/events/${ev.slug}`);
  const buy = buyer.locator('#buy');
  await expect(buy).toHaveText('Hết vé');
  await expect(buy).toHaveAttribute('aria-disabled', 'true');
  await expect(buy).not.toHaveAttribute('href', /./);
  await expect(buyer.locator('li[data-code="GA"] .badge')).toHaveText('Hết vé');

  // resume
  await page.getByRole('button', { name: 'Mở bán lại' }).click();
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'ON_SALE');
  await expect(page.locator('[data-fact="sale-stopped"]')).toHaveCount(0);
  await expect(async () => {
    await buyer.reload();
    await expect(buy).not.toHaveAttribute('aria-disabled', 'true', { timeout: 1_000 });
  }).toPass({ timeout: 15_000 });
  await expect(buy).toHaveAttribute('href', /./);
  await expect(buyer.locator('li[data-code="GA"] .badge')).toHaveText('Còn 50 vé');
});
