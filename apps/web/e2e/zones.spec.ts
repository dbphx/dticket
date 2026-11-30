// Zone tickets on the checkout: event `fan-meeting-zones` (created by `pnpm dev:seed-seated`, venue "Nhà hát Bến
// Thành", 12 zones VIP1–4 / A1–4 / B1–4, one GA ticket type per zone). The buyer clicks an area, picks a quantity,
// "Đặt vé" → the order is plain GA items of that zone's ticket type. A zone with nothing left is grey.
import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import { endLiveSessions, signIn, waitForEdgeState } from '../../waiting-page/e2e/helpers.js';

const SLUG = 'fan-meeting-zones';
const ADMIN = process.env.E2E_ADMIN_URL ?? 'http://localhost:8081';
const WEB = process.env.E2E_BASE_URL ?? 'http://localhost:8080';
const STAFF = { 'x-dev-staff': '00000000-0000-4000-8000-0000000000e2' };

interface AdminTT { id: string; code: string; capacity: number | null; zoneCode?: string | null }

async function zoneTypes(): Promise<AdminTT[]> {
  const list = await (await fetch(`${ADMIN}/v1/admin/events?q=${SLUG}`, { headers: STAFF })).json() as { items: { id: string; slug: string }[] };
  const ev = list.items.find((e) => e.slug === SLUG);
  if (!ev) throw new Error(`${SLUG} missing: run pnpm dev:seed-seated`);
  const full = await (await fetch(`${ADMIN}/v1/admin/events/${ev.id}`, { headers: STAFF })).json() as { shows: { ticketTypes: AdminTT[] }[] };
  return full.shows[0]!.ticketTypes;
}

/** The public "available" of a zone's ticket type (commerce's availability snapshot, ≤ ~1 s behind). */
async function publicAvailable(id: string): Promise<number | null> {
  const ev = await (await fetch(`${WEB}/v1/events/${SLUG}`, { headers: { 'cache-control': 'no-cache' } })).json() as
    { shows: { ticketTypes: { id: string; available: number | null }[] }[] };
  return ev.shows.flatMap((s) => s.ticketTypes).find((t) => t.id === id)?.available ?? null;
}

async function setCapacity(id: string, capacity: number): Promise<void> {
  const r = await fetch(`${ADMIN}/v1/admin/ticket-types/${id}`, {
    method: 'PATCH', headers: { ...STAFF, 'content-type': 'application/json' }, body: JSON.stringify({ capacity }),
  });
  if (!r.ok) throw new Error(`capacity → ${r.status} ${await r.text()}`);
}

test.describe.configure({ mode: 'serial' });

test.beforeAll(async () => {
  await endLiveSessions();
  await waitForEdgeState('OFF');
});

test('zones: click "Zone A1", pick 2, Đặt vé → one order of 2 A1 tickets; a zone with nothing left is grey', async ({ page }) => {
  const types = await zoneTypes();
  const b4 = types.find((t) => t.zoneCode === 'B4')!;
  const a1 = types.find((t) => t.zoneCode === 'A1')!;
  await setCapacity(b4.id, 0); // B4: nothing left
  try {
    await expect.poll(() => publicAvailable(b4.id), { timeout: 3_000 }).toBe(0);
    await signIn(page, randomUUID());
    const orders: { status: number; body: unknown }[] = [];
    page.on('response', async (r) => {
      if (r.request().method() === 'POST' && new URL(r.url()).pathname === '/v1/me/orders') {
        orders.push({ status: r.status(), body: r.request().postDataJSON() });
      }
    });
    await page.goto(`/checkout/${SLUG}`);
    await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK');
    const map = page.locator('#zonemap svg');
    await expect(map.locator('[data-zone]')).toHaveCount(12);
    await expect(page.locator('#ga-sec')).toBeHidden(); // zone tickets are not in the plain list

    // B4 is grey, says so, cannot be chosen
    const zb4 = map.locator('[data-zone="B4"]');
    await expect(zb4).toHaveAttribute('aria-disabled', 'true', { timeout: 15_000 });
    await expect(zb4).toHaveClass(/off/);
    await expect(zb4.locator('text.zprice')).toHaveText('Hết vé');
    await zb4.click({ force: true });
    await expect(zb4).toHaveAttribute('aria-pressed', 'false');

    // A1: click the area → its stepper → 2 → Đặt vé
    const za1 = map.locator('[data-zone="A1"]');
    await expect(za1).toHaveAttribute('aria-label', /Zone A1.*3\.700\.000/);
    await za1.click();
    await expect(za1).toHaveAttribute('aria-pressed', 'true');
    const row = page.locator(`#zone-pick li[data-tt="${a1.id}"]`);
    await expect(row).toBeVisible();
    await row.locator('.more').click();
    await row.locator('.more').click();
    await expect(row.locator('output')).toHaveText('2');
    await expect(page.locator('#sum')).toContainText('7.400.000');
    await page.locator('#place').click();
    await expect(page.locator('body')).toHaveAttribute('data-result', '201', { timeout: 30_000 });
    expect(orders).toHaveLength(1);
    expect(orders[0]!.status).toBe(201);
    expect((orders[0]!.body as { items: unknown[] }).items).toEqual([{ ticketTypeId: a1.id, qty: 2 }]);
    await page.locator('#cancel').click(); // give the 2 tickets back
    await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK', { timeout: 30_000 });
  } finally {
    await setCapacity(b4.id, b4.capacity ?? 150);
  }
});
