import { expect, test } from '@playwright/test';
import { BuyerApi, createSaleEvent, mockIpnForm, postIpn } from '../../../e2e/checkout-fixtures.js';

// "Email đã gửi": an order paid on the live stack (MOCK gateway, SMTP unset → LOGGED) shows up in the backoffice
// with its ticket codes; the detail shows the mail in a sandboxed iframe. Needs `pnpm full:up`.
test('a paid order: its ticket e-mail is listed (LOGGED, with codes) and opens in a sandboxed preview', async ({ page }) => {
  test.setTimeout(120_000); // the whole flow; the e-mail itself must show within 10 s of the payment (below)
  const ev = await createSaleEvent({ ga: { capacity: 20 }, slugPrefix: 'e2e-emails' });
  const buyer = await BuyerApi.create();
  const order = await buyer.order({ showId: ev.showId, items: [{ ticketTypeId: ev.gaId, qty: 2 }] }, `k-${Date.now()}`);
  expect(order.status, JSON.stringify(order.body)).toBe(201);
  const orderId = order.body.orderId;
  const pay = await buyer.call<{ payUrl: string }>('POST', `/v1/me/orders/${orderId}/payments`,
    { method: 'MOCK', buyerEmail: 'khach-e2e@example.com' }, { 'idempotency-key': `p-${Date.now()}` });
  expect(pay.status, JSON.stringify(pay.body)).toBeLessThan(300);
  expect(await postIpn(await mockIpnForm(pay.body.payUrl))).toBe(200);

  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
  await expect(page.getByRole('heading', { name: 'Sự kiện của tôi' })).toBeVisible();

  // from the event's Tổng quan
  await page.goto(`/backoffice/#/events/${ev.eventId}`);
  await page.locator('[data-link="emails"]').click();
  await expect(page.getByRole('heading', { name: 'Email đã gửi', level: 1 })).toBeVisible();
  const row = page.locator(`tr[data-order="${orderId}"]`);
  // asynchronous since the ticketing split: order.paid → relay → Kafka → ticketing (tickets.issue) → relay →
  // tickets.issued → the api's notification consumer → email.send. Bound: 10 s after the payment.
  await expect(async () => {
    await page.reload();
    await expect(row.locator('[data-status="LOGGED"]')).toBeVisible({ timeout: 1_000 });
  }).toPass({ timeout: 10_000 });
  await expect(row).toContainText('khach-e2e@example.com');
  // the codes cell (its <code>); since GO-API-131 the row's last cell is the "Truy vết" link
  const codes = (await row.locator('td code').textContent())!.trim().split(/\s+/);
  expect(codes).toHaveLength(2);
  for (const c of codes) expect(c).toMatch(/^[0-9A-HJKMNP-TV-Z]{10}$/);

  // filter by status
  await page.getByRole('link', { name: 'Thất bại' }).click();
  await expect(page.locator(`tr[data-order="${orderId}"]`)).toHaveCount(0);
  await page.getByRole('link', { name: 'Đã ghi (chưa gửi thật)' }).click();
  await expect(page.locator(`tr[data-order="${orderId}"]`)).toHaveCount(1);

  // detail: sandboxed iframe shows the event title
  await row.locator('a[href^="#/emails/"]').click(); // the time links to the detail (the row's other link: "Truy vết")
  const frame = page.locator('iframe[data-mail-html]');
  await expect(frame).toHaveAttribute('sandbox', '');
  await expect(page.frameLocator('iframe[data-mail-html]').locator('body')).toContainText(`E2E ${ev.slug}`);
  await expect(page.locator('pre.mail-text')).toContainText(codes[0]!);

  // resend: asks in the page, then back to a delivered mail
  await page.getByRole('button', { name: 'Gửi lại', exact: true }).click();
  await expect(page.locator('[data-warn="resend-email"]')).toContainText('Gửi lại email này tới khach-e2e@example.com?');
  await page.locator('[data-warn="resend-email"]').getByRole('button', { name: 'Gửi lại' }).click();
  await expect(page.locator('#flash')).toContainText('Đã xếp lịch gửi lại email.');
  await expect(async () => {
    await page.reload();
    await expect(page.locator('.email-detail [data-status="LOGGED"]')).toBeVisible({ timeout: 1_000 });
  }).toPass({ timeout: 30_000 });
});
