// Check-in PWA e2e (GO-API-103, spec 03 §4) against `pnpm full:up` (MOCK gateway, backoffice :8081, psql through
// docker compose; the web image bakes the PWA in with the window.__dtScan hook, `pnpm pages:build`). Run it with
// `pnpm e2e:checkin` or `pnpm e2e --project checkin` (the compose project defaults to dticket-full).
//   enroll device A from the admin code (as the QR text), bootstrap, scan a bought ticket → OK, again → ĐÃ QUÉT;
//   offline: 20 scans queued (and the page reloads from its service worker), online: all 20 on the server in order;
//   a ticket voided meanwhile → "Vé đã huỷ" after the next sync; device B scanning, offline, a ticket device A had
//   checked in → after its upload the anomaly list shows it and B's screen says so; manual code entry.
import { randomUUID } from 'node:crypto';
import { expect, test, type BrowserContext, type Page } from '@playwright/test';
import { EDGE_URL, endLiveSessions, waitForEdgeState } from '../../apps/waiting-page/e2e/helpers.js';
import { psql } from '../chaos/harness.js';
import { BuyerApi, admin, createSaleEvent, mockIpnForm, postIpn, sqlValue } from '../checkout-fixtures.js';

process.env.E2E_COMPOSE_PROJECT ??= 'dticket-full';
test.describe.configure({ mode: 'serial' });

const N = 25;
interface T { id: string; code: string; qr: string }
interface Stats { valid: number; checkedIn: number; errors: Record<string, number> }
interface Anomaly { kind: string; ticketId: string | null; ticketCode: string | null; gateName: string | null; deviceLabel: string | null; serverResult: string }

let showId = '';
let tickets: T[] = [];
let gateA = '';
let gateB = '';
let ctxA: BrowserContext;
let pageA: Page;
let ctxB: BrowserContext;

test.beforeAll(async ({ browser }) => {
  await endLiveSessions();
  await waitForEdgeState('OFF');
  // two devices, each its own browser profile (a Playwright page of the default context is torn down after each test)
  const opts = { baseURL: EDGE_URL, locale: 'vi-VN', permissions: ['camera' as const] };
  ctxA = await browser.newContext(opts);
  pageA = await ctxA.newPage();
  ctxB = await browser.newContext(opts);
});

test.afterAll(async () => {
  await ctxA?.close();
  await ctxB?.close();
});

const scan = (page: Page, text: string) => page.evaluate((t) => (window as unknown as { __dtScan(t: string): Promise<void> }).__dtScan(t), text);
const stats = () => admin<Stats>('GET', `/v1/admin/shows/${showId}/checkin/stats`);
const anomalies = async () => (await admin<{ anomalies: Anomaly[] }>('GET', `/v1/admin/shows/${showId}/checkin/anomalies`)).anomalies;

async function enrolled(page: Page, label: string, gateId: string, how: 'qr' | 'typed'): Promise<void> {
  const d = await admin<{ deviceId: string; enrollCode: string }>('POST', `/v1/admin/shows/${showId}/checkin/devices`, { label, gateId });
  expect(d.enrollCode).toMatch(/^[0-9A-Z]{8}$/);
  await page.goto('/checkin/');
  await expect(page.locator('body')).toHaveAttribute('data-screen', 'enroll');
  await expect(page.getByRole('heading', { name: 'Ghép máy soát vé' })).toBeVisible();
  if (how === 'qr') {
    // what the camera reads from the admin's QR (DTENROLL:{code})
    await scan(page, `DTENROLL:${d.enrollCode}`);
  } else {
    await page.getByLabel('Mã ghép máy').fill(d.enrollCode.toLowerCase());
    await page.getByRole('button', { name: 'Ghép máy' }).click();
  }
  await expect(page.locator('body')).toHaveAttribute('data-screen', 'scan', { timeout: 60_000 });
  await expect(page.locator('#device-label')).toHaveText(label);
  await expect(page.locator('#sync-status')).toHaveText(/^Đồng bộ lúc \d\d:\d\d:\d\d$/, { timeout: 30_000 });
}

const result = (page: Page) => page.locator('#result');

test('setup: 25 tickets bought, two gates, the PWA is served and installable', async ({ page, request }) => {
  const ev = await createSaleEvent({ ga: { capacity: 100, price: 100_000, maxPerOrder: 30 }, slugPrefix: 'e2e-checkin' });
  showId = ev.showId;
  // the per-customer limit of a show is 10 tickets: three buyers
  for (const qty of [9, 8, 8]) {
    const b = await BuyerApi.create();
    const o = await b.order({ showId, items: [{ ticketTypeId: ev.gaId, qty }] }, randomUUID());
    expect(o.status, JSON.stringify(o.body)).toBe(201);
    const p = await b.pay(o.body.orderId, 'MOCK');
    expect(p.status, JSON.stringify(p.body)).toBe(200);
    expect(await postIpn(await mockIpnForm(p.body.payUrl, 'pay'))).toBeLessThan(300);
  }
  await expect.poll(() => sqlValue(`SELECT count(*) FROM ticketing.ticket WHERE show_id = '${showId}' AND qr_payload IS NOT NULL`, 'ticketing'), { timeout: 60_000, intervals: [1_000] }).toBe(String(N));
  tickets = (await psql(`SELECT id, code, qr_payload FROM ticketing.ticket WHERE show_id = '${showId}' ORDER BY code`, 'ticketing')).map(([id, code, qr]) => ({ id: id!, code: code!, qr: qr! }));
  expect(tickets).toHaveLength(N);

  gateA = (await admin<{ id: string }>('POST', `/v1/admin/shows/${showId}/checkin/gates`, { name: 'Cổng A' })).id;
  gateB = (await admin<{ id: string }>('POST', `/v1/admin/shows/${showId}/checkin/gates`, { name: 'Cổng B' })).id;

  // /checkin/ is the PWA: html no-cache, the worker no-cache, the manifest; /checkin → /checkin/
  const html = await request.get('/checkin/');
  expect(html.status()).toBe(200);
  expect(html.headers()['cache-control']).toBe('no-cache');
  expect(await html.text()).toContain('/checkin/manifest.webmanifest');
  const sw = await request.get('/checkin/sw.js');
  expect(sw.status()).toBe(200);
  expect(sw.headers()['cache-control']).toBe('no-cache');
  const manifest = await (await request.get('/checkin/manifest.webmanifest')).json() as { start_url: string; scope: string; display: string };
  expect(manifest).toMatchObject({ start_url: '/checkin/', scope: '/checkin/', display: 'standalone' });
  expect((await request.get('/checkin', { maxRedirects: 0 })).status()).toBe(302);
});

test('device A: enroll with the admin QR text, bootstrap, scan OK then ĐÃ QUÉT', async () => {
  await enrolled(pageA, 'A-01', gateA, 'qr');
  await expect(pageA.locator('#gate-name')).toHaveText('Cổng A');
  // the (fake) camera is on: a stream on the video and no "camera unavailable" note
  await expect.poll(() => pageA.evaluate(() => !!(document.querySelector('video') as HTMLVideoElement | null)?.srcObject)).toBe(true);
  await expect(pageA.locator('.cam-note')).toBeHidden();
  await expect(pageA.locator('#counts')).toHaveText(`Đã vào 0 / ${N} vé`);

  // the device key is not extractable, the token is there, and no ticket row holds personal data
  const stored = await pageA.evaluate(() => new Promise<{ extractable: boolean; hasToken: boolean; tickets: string }>((res, rej) => {
    const o = indexedDB.open('dticket-checkin');
    o.onerror = () => rej(o.error);
    o.onsuccess = () => {
      const db = o.result;
      const tx = db.transaction(['meta', 'tickets']);
      const key = tx.objectStore('meta').get('cryptoKey');
      const dev = tx.objectStore('meta').get('device');
      const all = tx.objectStore('tickets').getAll();
      tx.oncomplete = () => res({ extractable: (key.result as CryptoKey).extractable, hasToken: !!(dev.result as { token?: string }).token, tickets: JSON.stringify(all.result) });
    };
  }));
  expect(stored.extractable).toBe(false);
  expect(stored.hasToken).toBe(true);
  expect(stored.tickets).not.toMatch(/@|email|phone|buyer|owner/i);

  // the OK overlay closes by itself after 1.5 s; on a loaded host Playwright's polling can miss it, so record it in the page
  await pageA.evaluate(() => {
    const w = window as unknown as { __seen: { kind: string | null; h1: string; p: string }[] };
    w.__seen = [];
    const el = document.querySelector('#result')!;
    new MutationObserver(() => {
      if (!el.hasAttribute('hidden') && el.getAttribute('data-kind')) w.__seen.push({ kind: el.getAttribute('data-kind'), h1: el.querySelector('h1')?.textContent ?? '', p: el.querySelector('p')?.textContent ?? '' });
    }).observe(el, { attributes: true, childList: true, subtree: true, characterData: true });
  });
  await scan(pageA, tickets[0]!.qr);
  await expect.poll(() => pageA.evaluate(() => (window as unknown as { __seen: { kind: string; h1: string; p: string }[] }).__seen.at(-1) ?? null), { timeout: 30_000 })
    .toMatchObject({ kind: 'OK', h1: 'OK', p: 'Vé thường' });
  await expect(result(pageA)).toBeHidden({ timeout: 10_000 }); // auto-closes after 1.5 s
  await expect(pageA.locator('#counts')).toHaveText(`Đã vào 1 / ${N} vé`);
  await expect.poll(async () => (await stats()).checkedIn, { timeout: 30_000 }).toBe(1);

  // the same QR within 3 s is the same frame, not a second scan; after that it is "already scanned"
  await scan(pageA, tickets[0]!.qr);
  await expect(result(pageA)).toBeHidden();
  await pageA.waitForTimeout(3_200);
  await scan(pageA, tickets[0]!.qr);
  await expect(result(pageA)).toHaveAttribute('data-kind', 'ALREADY');
  await expect(result(pageA).locator('h1')).toHaveText('ĐÃ QUÉT');
  await expect(result(pageA).locator('p')).toHaveText(/^lúc \d\d:\d\d ở Cổng A \(máy A-01\)$/);
  await pageA.waitForTimeout(2_000);
  await expect(result(pageA)).toBeVisible(); // an error waits for a tap
  await result(pageA).click();
  await expect(result(pageA)).toBeHidden();
});

test('device B enrols by typing the code', async () => {
  const pageB = await ctxB.newPage();
  await enrolled(pageB, 'B-01', gateB, 'typed');
  await expect(pageB.locator('#gate-name')).toHaveText('Cổng B');
  await expect(pageB.locator('#counts')).toContainText(`/ ${N} vé`);
});

test('offline: 20 scans queue and survive a reload; back online they reach the server in order', async () => {
  await pageA.goto('/checkin/');
  await expect(pageA.locator('body')).toHaveAttribute('data-screen', 'scan');
  // the service worker holds the shell: wait until it controls the pageA, then go offline
  await expect.poll(() => pageA.evaluate(() => !!navigator.serviceWorker.controller), { timeout: 30_000 }).toBe(true);
  const cached = await pageA.evaluate(async () => {
    const out: string[] = [];
    for (const n of await caches.keys()) for (const r of await (await caches.open(n)).keys()) out.push(new URL(r.url).pathname);
    return out;
  });
  expect(cached).toContain('/checkin/');
  expect(cached.some((c) => c.startsWith('/checkin/assets/'))).toBe(true);
  expect(cached.filter((c) => c.startsWith('/v1/'))).toEqual([]);

  await ctxA.setOffline(true);
  try {
    await expect(pageA.locator('#net')).toHaveAttribute('data-online', 'false', { timeout: 15_000 });
    const batch = tickets.slice(1, 21);
    for (const t of batch) {
      await scan(pageA, t.qr);
      await expect(result(pageA)).toHaveAttribute('data-kind', 'OK');
    }
    await expect(pageA.locator('#pending')).toHaveAttribute('data-count', '20');
    await expect(pageA.locator('#counts')).toHaveText(`Đã vào 21 / ${N} vé`);
    expect((await stats()).checkedIn).toBe(1); // the server knows nothing yet

    // reload with no network: the shell from the service worker, the outbox and tickets from IndexedDB
    await pageA.reload();
    await expect(pageA.locator('body')).toHaveAttribute('data-screen', 'scan');
    await expect(pageA.locator('#pending')).toHaveAttribute('data-count', '20');
    await expect(pageA.locator('#counts')).toHaveText(`Đã vào 21 / ${N} vé`);
    // and a ticket scanned before the reload is "already scanned" now
    await scan(pageA, batch[0]!.qr);
    await expect(result(pageA)).toHaveAttribute('data-kind', 'ALREADY');
    await result(pageA).click();
  } finally {
    await ctxA.setOffline(false);
  }

  await expect(pageA.locator('#pending')).toHaveAttribute('data-count', '0', { timeout: 60_000 });
  await expect.poll(async () => (await stats()).checkedIn, { timeout: 30_000 }).toBe(21);
  // in order: by scanned_at (and the UUIDv7 ids) the 21 OK scans are the order they were made in
  const rows = await psql(`SELECT ticket_id, id FROM ticketing.checkin_scan WHERE show_id = '${showId}' AND server_result = 'OK' ORDER BY scanned_at, id`, 'ticketing');
  expect(rows.map((r) => r[0])).toEqual(tickets.slice(0, 21).map((t) => t.id));
  const ids = rows.map((r) => r[1]!);
  expect([...ids].sort()).toEqual(ids);
  // the sync status bar is fresh
  await expect(pageA.locator('#sync-status')).toHaveAttribute('data-level', 'ok');
});

test('a ticket voided on the server shows "Vé đã huỷ" after the next sync', async () => {
  const t = tickets[21]!;
  await expect(pageA.locator('#counts')).toContainText(`/ ${N} vé`);
  await psql(`UPDATE ticketing.ticket SET status = 'VOID', void_reason = 'ADMIN', voided_at = now(), change_seq = nextval('ticketing.ticket_change_seq') WHERE id = '${t.id}'`, 'ticketing');
  await expect(pageA.locator('#counts')).toHaveText(`Đã vào 21 / ${N - 1} vé`, { timeout: 30_000 });
  await scan(pageA, t.qr);
  await expect(result(pageA)).toHaveAttribute('data-kind', 'INVALID');
  await expect(result(pageA).locator('h1')).toHaveText('VÉ KHÔNG HỢP LỆ');
  await expect(result(pageA).locator('p')).toHaveText('Vé đã huỷ');
  await result(pageA).click();
  await expect.poll(async () => (await stats()).errors?.VOID ?? 0, { timeout: 30_000 }).toBeGreaterThanOrEqual(1);
});

test('second device offline scans a ticket device A already checked in: the anomaly list shows it', async () => {
  const pageB = ctxB.pages()[0]!;
  const t = tickets[22]!;
  await ctxB.setOffline(true);
  try {
    await expect(pageB.locator('#net')).toHaveAttribute('data-online', 'false', { timeout: 15_000 });
    await scan(pageA, t.qr); // device A, online
    await expect(result(pageA)).toHaveAttribute('data-kind', 'OK');
    await expect.poll(async () => (await stats()).checkedIn, { timeout: 30_000 }).toBe(22);
    await scan(pageB, t.qr); // device B has not heard of it
    await expect(result(pageB)).toHaveAttribute('data-kind', 'OK');
    await expect(pageB.locator('#pending')).toHaveAttribute('data-count', '1');
  } finally {
    await ctxB.setOffline(false);
  }
  await expect(pageB.locator('#pending')).toHaveAttribute('data-count', '0', { timeout: 60_000 });
  await expect(pageB.locator('#banner')).toContainText(`Vé ${t.code} vừa được xác định là trùng`, { timeout: 30_000 });
  const list = await anomalies();
  const dup = list.find((a) => a.kind === 'DUPLICATE' && a.ticketId === t.id);
  expect(dup, JSON.stringify(list)).toBeTruthy();
  expect(dup).toMatchObject({ deviceLabel: 'B-01', serverResult: 'DUPLICATE' });
  expect(await sqlValue(`SELECT status FROM ticketing.ticket WHERE id = '${t.id}'`, 'ticketing')).toBe('CHECKED_IN');
});

test('manual code entry: Crockford-normalised, found offline-style, second confirm, MANUAL_CODE scan', async () => {
  const t = tickets[23]!;
  await pageA.getByRole('button', { name: 'Nhập mã' }).click();
  const sheet = pageA.getByRole('dialog', { name: 'Nhập mã vé' });
  const typed = ` ${t.code.slice(0, 4).toLowerCase()}-${t.code.slice(4)} `;
  await sheet.getByLabel('Mã vé').fill(typed);
  await sheet.getByRole('button', { name: 'Tra mã' }).click();
  await expect(sheet.locator('.card')).toContainText(t.code);
  await expect(sheet.locator('.card')).toContainText('Vé thường');
  expect(await sqlValue(`SELECT count(*) FROM ticketing.checkin_scan WHERE ticket_id = '${t.id}'`, 'ticketing')).toBe('0'); // nothing written before "Cho vào"
  await sheet.getByRole('button', { name: 'Cho vào' }).click();
  await expect(result(pageA)).toHaveAttribute('data-kind', 'OK');
  await expect.poll(() => sqlValue(`SELECT method || '/' || server_result FROM ticketing.checkin_scan WHERE ticket_id = '${t.id}'`, 'ticketing'), { timeout: 30_000 }).toBe('MANUAL_CODE/OK');

  // a typed code of a ticket that is checked in reads like a scan
  await pageA.getByRole('button', { name: 'Nhập mã' }).click();
  const again = pageA.getByRole('dialog', { name: 'Nhập mã vé' });
  await again.getByLabel('Mã vé').fill(t.code);
  await again.getByRole('button', { name: 'Tra mã' }).click();
  await expect(result(pageA).locator('h1')).toHaveText('ĐÃ QUÉT');
  await result(pageA).click();

  // history lists this device's scans; nothing was rejected
  await pageA.getByRole('button', { name: 'Lịch sử' }).click();
  const hist = pageA.getByRole('dialog', { name: 'Lịch sử quét' });
  await expect(hist.locator('#local-list li').first()).toBeVisible();
  await expect(hist.locator('#rejected-list li')).toHaveCount(0);
});

test('a ticket QR of this show with a forged signature and plain text are refused', async () => {
  await pageA.getByRole('button', { name: 'Đóng' }).click();
  await scan(pageA, 'hello');
  await expect(result(pageA).locator('h1')).toHaveText('VÉ KHÔNG HỢP LỆ');
  await expect(result(pageA).locator('p')).toHaveText('Không đọc được mã');
  await result(pageA).click();
  const t = tickets[24]!;
  const forged = t.qr.slice(0, -4) + (t.qr.slice(-4) === 'AAAA' ? 'BBBB' : 'AAAA');
  await scan(pageA, forged);
  await expect(result(pageA).locator('h1')).toHaveText('VÉ KHÔNG HỢP LỆ');
  await expect(result(pageA).locator('p')).toHaveText('Vé giả hoặc đã bị thay thế');
  await result(pageA).click();
  expect(await sqlValue(`SELECT status FROM ticketing.ticket WHERE id = '${t.id}'`, 'ticketing')).toBe('VALID');
});
