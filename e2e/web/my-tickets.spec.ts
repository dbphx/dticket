// "Vé của tôi" e2e (GO-API-99, spec 03 §2.5) against `pnpm full:up` (MOCK gateway, backoffice :8081, psql through
// docker compose); runs in the checkout project: `pnpm e2e:checkout -g "my tickets"`.
//   buy 1 GA ticket (mock pay) → "Xem vé" → /tickets shows it; the QR drawn on the page decodes (jsqr) to the
//   ticket's signed text, which @dticket/qr verifies with the stack's public key (ticketing.ticket_signing_key);
//   offline (context.setOffline) + reload → the page (service worker) and the ticket (localStorage) are still
//   there with "Cập nhật lúc hh:mm"; another account on the same browser never sees that copy; staff cancel the show → refund → ticket void → "Vé đã huỷ", no QR.
import { randomUUID } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import jsQR from 'jsqr';
import { endLiveSessions, signIn, token, waitForEdgeState } from '../../apps/waiting-page/e2e/helpers.js';
import { verify } from '../../packages/qr/src/index.js';
import { psql } from '../chaos/harness.js';
import { admin, createSaleEvent, sqlValue } from '../checkout-fixtures.js';

test.describe.configure({ mode: 'serial' });

test.beforeAll(async () => {
  await endLiveSessions();
  await waitForEdgeState('OFF');
});

/** The verify keys of the stack: kid → raw Ed25519 public key (ACTIVE and RETIRED). */
async function signingKeys(): Promise<Map<number, Uint8Array>> {
  const rows = await psql(`SELECT kid, encode(public_key, 'hex') FROM ticketing.ticket_signing_key WHERE status <> 'REVOKED'`, 'ticketing');
  return new Map(rows.map(([kid, hex]) => [Number(kid), Uint8Array.from(Buffer.from(hex!, 'hex'))]));
}

/** Draws the page's QR SVG on a canvas (crisp, 8 px a module) and decodes it with jsqr. */
async function decodeQr(page: Page, selector: string): Promise<string | null> {
  const img = await page.locator(selector).first().evaluate(async (svg) => {
    const vb = (svg.getAttribute('viewBox') ?? '').split(' ').map(Number);
    const size = (vb[2] ?? 0) * 8;
    const im = new Image();
    im.src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(new XMLSerializer().serializeToString(svg));
    await im.decode();
    const c = document.createElement('canvas');
    c.width = c.height = size;
    const ctx = c.getContext('2d')!;
    ctx.imageSmoothingEnabled = false;
    ctx.drawImage(im, 0, 0, size, size);
    const d = ctx.getImageData(0, 0, size, size).data;
    let s = '';
    for (let i = 0; i < d.length; i += 8192) s += String.fromCharCode(...d.subarray(i, i + 8192));
    return { size, b64: btoa(s) };
  });
  const rgba = new Uint8ClampedArray(Buffer.from(img.b64, 'base64'));
  return jsQR(rgba, img.size, img.size)?.data ?? null;
}

test('my tickets: buy → /tickets with a QR that verifies; offline reload keeps it; show cancelled → "Vé đã huỷ"', async ({ page, context }) => {
  const ev = await createSaleEvent({ ga: { capacity: 20, price: 250_000 }, slugPrefix: 'e2e-my-tickets' });
  const cid = randomUUID();
  await signIn(page, cid);
  await page.goto(`/checkout/${ev.slug}`);
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
  await page.getByRole('button', { name: 'Thêm 1 Vé thường' }).click();
  await page.getByRole('button', { name: 'Đặt vé' }).click();
  await expect(page.locator('body')).toHaveAttribute('data-step', 'ORDER');
  const orderId = (await page.locator('#order-id').textContent())!;
  await page.getByLabel('Email nhận vé').fill('my-tickets-e2e@example.com');
  await page.getByRole('button', { name: /^Thanh toán 250\.000/ }).click();
  await page.waitForURL((u) => u.pathname === '/v1/payments/mock/pay');
  await page.getByRole('button', { name: 'Thanh toán', exact: true }).click();
  await page.waitForURL((u) => u.pathname === '/payment-result' && u.searchParams.get('orderId') === orderId);
  await expect(page.locator('body')).toHaveAttribute('data-state', 'PAID', { timeout: 30_000 });

  // "Xem vé" → Vé của tôi; the ticket is issued asynchronously (order.paid → ticketing): reload until it is there
  await page.locator('#to-tickets').click();
  await page.waitForURL((u) => u.pathname === '/tickets');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Vé của tôi');
  const ticket = page.locator('.my-ticket');
  await expect(async () => {
    await page.reload();
    await expect(page.locator('body')).toHaveAttribute('data-state', 'READY', { timeout: 5_000 });
    await expect(ticket).toHaveCount(1, { timeout: 1_000 });
  }).toPass({ timeout: 30_000 });
  const ticketId = (await ticket.getAttribute('data-ticket'))!;
  const show = page.locator(`.show[data-show="${ev.showId}"]`);
  await expect(show.locator('h2')).toHaveText(`E2E ${ev.slug}`);
  await expect(show.locator('.when')).toHaveText(/\d\d\/\d\d\/\d{4} · \d\d:\d\d/);
  await expect(ticket.locator('.code')).toHaveText(await sqlValue(`SELECT code FROM ticketing.ticket WHERE id = '${ticketId}'`, 'ticketing'));
  await expect(page.locator('#hint')).toHaveText('Tăng độ sáng màn hình khi quét vé');

  // the QR on screen is the ticket's signed text, and it verifies offline with the public key
  const svg = `[data-ticket="${ticketId}"] svg.qr`;
  await expect(page.locator(svg)).toHaveAttribute('data-mode', 'alphanumeric');
  const text = await decodeQr(page, svg);
  expect(text).toBe(await sqlValue(`SELECT qr_payload FROM ticketing.ticket WHERE id = '${ticketId}'`, 'ticketing'));
  const v = await verify(text!, await signingKeys());
  expect(v.ok, JSON.stringify(v)).toBe(true);
  if (v.ok) expect(v.payload.showId).toBe(ev.showId);

  // "Phóng to QR": the white full-screen QR, same text
  await ticket.getByRole('button', { name: 'Phóng to QR' }).click();
  await expect(page.locator('#qr-full')).toBeVisible();
  expect(await decodeQr(page, '#qr-full svg.qr')).toBe(text);
  await page.keyboard.press('Escape');
  await expect(page.locator('#qr-full')).toBeHidden();

  // the service worker controls the page and its cache holds the shell and assets, never an api answer
  await expect.poll(() => page.evaluate(() => !!navigator.serviceWorker.controller), { timeout: 15_000 }).toBe(true);
  const cached = await page.evaluate(async () => {
    const out: string[] = [];
    for (const n of await caches.keys()) for (const r of await (await caches.open(n)).keys()) out.push(new URL(r.url).pathname);
    return out;
  });
  expect(cached).toContain('/tickets');
  expect(cached.some((p) => p.startsWith('/_web/'))).toBe(true);
  expect(cached.filter((p) => p.startsWith('/v1/'))).toEqual([]);
  const saved = await page.evaluate(() => JSON.parse(localStorage.getItem('dt_my_tickets_v1') ?? 'null') as { savedAt: string } | null);
  expect(saved?.savedAt).toBeTruthy();

  // offline: reload → the page from the service worker, the ticket and its QR from the saved copy
  await context.setOffline(true);
  try {
    await page.reload();
    await expect(page.locator('body')).toHaveAttribute('data-state', 'CACHED');
    await expect(page.locator('#offline')).toHaveText(/^Cập nhật lúc \d\d:\d\d$/);
    await expect(page.locator(`[data-ticket="${ticketId}"]`)).toBeVisible();
    expect(await decodeQr(page, svg)).toBe(text);
  } finally {
    await context.setOffline(false);
  }

  // another account signs in on this browser (no sign-out before): offline, the first one's copy is never shown
  const mine = await page.evaluate(() => sessionStorage.getItem('dt_access'));
  await page.evaluate((v) => sessionStorage.setItem('dt_access', v), await token(randomUUID()));
  await context.setOffline(true);
  try {
    await page.reload();
    await expect(page.locator('body')).toHaveAttribute('data-state', 'ERROR');
    await expect(page.locator('.my-ticket')).toHaveCount(0);
    expect(await page.evaluate(() => localStorage.getItem('dt_my_tickets_v1'))).toBeNull();
  } finally {
    await context.setOffline(false);
  }
  await page.evaluate((v) => sessionStorage.setItem('dt_access', v!), mine);

  // staff cancel the show → orders.cancel_show → refund → ticket VOID (SHOW_CANCELLED)
  await admin('POST', `/v1/admin/shows/${ev.showId}/cancel`, { reason: 'e2e my tickets' });
  await expect(async () => {
    await page.reload();
    await expect(page.locator('body')).toHaveAttribute('data-state', 'READY', { timeout: 5_000 });
    await expect(page.locator(`[data-ticket="${ticketId}"]`)).toHaveAttribute('data-status', 'VOID', { timeout: 1_000 });
  }).toPass({ timeout: 30_000 });
  const voided = page.locator(`[data-ticket="${ticketId}"]`);
  await expect(voided.locator('.status')).toHaveText('Vé đã huỷ');
  await expect(voided.locator('svg')).toHaveCount(0);
  await expect(voided.getByRole('button', { name: 'Phóng to QR' })).toHaveCount(0);
  expect(await sqlValue(`SELECT void_reason FROM ticketing.ticket WHERE id = '${ticketId}'`, 'ticketing')).toBe('SHOW_CANCELLED');
});
