import { expect, test, type APIRequestContext, type Page } from '@playwright/test';
import { action, createSession, endLiveSessions, waitForState } from '../../waiting-page/e2e/helpers.js';

// The event page's "Phòng chờ" tab: the waiting-room session that sells this event (queue-http's admin API,
// proxied by the backoffice listener at /admin/v1/waiting-room/). Each event has its own queue with one live
// session at a time; another event's live session does not block this one. The tests end every live session
// first and at the end.
const STAFF = '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc"
const p2 = (n: number) => String(n).padStart(2, '0');
function vn(ms: number): string {
  const d = new Date(Date.now() + ms + 7 * 3600_000);
  return `${d.getUTCFullYear()}-${p2(d.getUTCMonth() + 1)}-${p2(d.getUTCDate())}T${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}`;
}

test.describe.configure({ mode: 'serial' });
test.beforeAll(async () => { await endLiveSessions(); });
test.afterAll(async () => { await endLiveSessions(); });

async function newEvent(request: APIRequestContext, tag: string): Promise<{ id: string }> {
  const slug = `e2e-phong-cho-${tag}-${Date.now()}`;
  const r = await request.post('/v1/admin/events', {
    headers: { 'x-dev-staff': STAFF }, data: { slug, title: `E2E phòng chờ ${slug.slice(-6)}`, categoryId: CATEGORY, organizerName: 'dticket e2e' },
  });
  expect(r.ok(), await r.text()).toBe(true);
  return (await r.json()) as { id: string };
}

async function signIn(page: Page): Promise<void> {
  page.on('dialog', (d) => void d.accept());
  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
}

test('event page → Phòng chờ: create the session for this event, change the cap, see it on Tổng quan, end it', async ({ page, request }) => {
  const ev = await newEvent(request, 'a');
  await signIn(page);
  await page.goto(`/backoffice/#/events/${ev.id}?tab=waiting`);

  // no session yet: the create form, in plain words
  const form = page.getByRole('form', { name: 'Tạo phiên phòng chờ' });
  await form.getByLabel('Giờ mở cửa phòng chờ (giờ VN)').fill(vn(2 * 3600_000));
  await form.getByLabel('Số người tối đa đang mua cùng lúc').fill('50');
  await form.getByLabel('Thời gian được ở trong trang mua vé (phút)').fill('10');
  await form.getByRole('button', { name: 'Tạo phiên phòng chờ' }).click();
  await expect(page.getByRole('status')).toContainText('Đã tạo phiên phòng chờ');
  const card = page.locator('.wr-session');
  await expect(card).toHaveAttribute('data-wr-state', 'SCHEDULED');
  await expect(card).toContainText('Mỗi người được ở trong trang mua vé 10 phút');
  await expect(card.locator('[data-wr-action]')).toHaveText(['Mở hàng chờ ngay', 'Kết thúc phiên']);

  // change the cap of people buying at the same time
  const cap = card.getByLabel('Số người tối đa đang mua cùng lúc');
  await expect(cap).toHaveValue('50');
  await cap.fill('80');
  await card.getByRole('button', { name: 'Lưu thay đổi' }).click();
  await expect(page.getByRole('status')).toContainText('Đã lưu phiên phòng chờ');
  await expect(page.locator('.wr-session').getByLabel('Số người tối đa đang mua cùng lúc')).toHaveValue('80');

  // Tổng quan shows it
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Tổng quan', exact: true }).click();
  const ov = page.locator('[data-wr-overview]');
  await expect(ov).toHaveAttribute('data-wr-overview', 'SCHEDULED');
  await expect(ov).toContainText('tối đa 80 người mua cùng lúc, mỗi người 10 phút');

  // end it: the create form comes back, the ended session is listed
  await ov.getByRole('link', { name: 'Quản lý phòng chờ' }).click();
  await page.locator('.wr-session').getByRole('button', { name: 'Kết thúc phiên' }).click();
  await expect(page.getByRole('status')).toContainText('Kết thúc phiên');
  await expect(page.getByRole('form', { name: 'Tạo phiên phòng chờ' })).toBeVisible();
  await expect(page.getByRole('region', { name: 'Phiên đã kết thúc' })).toContainText('tối đa 80 người cùng lúc');
  // keep the dev catalog clean
  await request.post(`/v1/admin/events/${ev.id}/cancel`, { headers: { 'x-dev-staff': STAFF }, data: { reason: 'e2e dọn dẹp' } });
});

test("E1's session is live: E2's tab still offers the form and creating E2's session succeeds; each tab shows only its own", async ({ page, request }) => {
  const [e1, e2] = [await newEvent(request, 'e1'), await newEvent(request, 'e2')];
  const now = Date.now();
  const s1 = await createSession({ eventId: e1.id, prequeueAt: new Date(now + 5 * 60_000).toISOString(),
    opensAt: new Date(now + 10 * 60_000).toISOString(), rate: 70, maxActive: 10 });
  await action(s1.id, 'open-prequeue');
  await waitForState(s1.id, 'PREQUEUE');

  await signIn(page);
  await page.goto(`/backoffice/#/events/${e2.id}?tab=waiting`);
  const tab = page.getByRole('region', { name: 'Phòng chờ' });
  await expect(tab).toContainText('Sự kiện này có hàng chờ riêng');
  await expect(tab).not.toContainText('Cả trang dùng chung một hàng chờ');
  await expect(page.locator('[data-wr="other"]')).toHaveCount(0);
  const form = page.getByRole('form', { name: 'Tạo phiên phòng chờ' });
  await form.getByLabel('Giờ mở cửa phòng chờ (giờ VN)').fill(vn(2 * 3600_000));
  await form.getByLabel('Số người tối đa đang mua cùng lúc').fill('5');
  await form.getByRole('button', { name: 'Tạo phiên phòng chờ' }).click();
  await expect(page.getByRole('status')).toContainText('Đã tạo phiên phòng chờ');
  const card = page.locator('.wr-session');
  await expect(card).toHaveAttribute('data-wr-state', 'SCHEDULED');
  await expect(card.getByLabel('Số người tối đa đang mua cùng lúc')).toHaveValue('5');

  // E1's tab shows E1's live session (not E2's); its overview too
  await page.goto(`/backoffice/#/events/${e1.id}?tab=waiting`);
  await expect(page.locator('.wr-session')).toHaveAttribute('data-wr-state', 'PREQUEUE');
  await expect(page.locator('.wr-session h3')).toHaveText(`Phiên phòng chờ #${s1.epoch}`);
  await page.goto(`/backoffice/#/events/${e1.id}`);
  await expect(page.locator('[data-wr-overview]')).toHaveAttribute('data-wr-overview', 'PREQUEUE');

  await endLiveSessions();
  for (const ev of [e1, e2]) {
    await request.post(`/v1/admin/events/${ev.id}/cancel`, { headers: { 'x-dev-staff': STAFF }, data: { reason: 'e2e dọn dẹp' } });
  }
});
