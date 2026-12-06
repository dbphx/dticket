import { expect, test } from '@playwright/test';

// Choosing a seat map for an event (backoffice): the seat map comes with the venue. Staff pick "Nhà hát Hoà Bình"
// (dev seed venue; its map is uploaded by `pnpm dev:seed-seated`, or here if missing), see the map, add the show
// (its seats are made from the map at once), add one "Chọn ghế" ticket type per price and assign sections by
// ticking them. Also: a new venue can be added and starts without a seat map.
const p2 = (n: number) => String(n).padStart(2, '0');
function vn(ms: number): string {
  const d = new Date(Date.now() + ms + 7 * 3600_000);
  return `${d.getUTCFullYear()}-${p2(d.getUTCMonth() + 1)}-${p2(d.getUTCDate())}T${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}`;
}
const HOA_BINH = '01900000-0000-7000-8000-000000000003';
const STAFF = '00000000-0000-4000-8000-0000000000e2';

test.beforeAll(async ({ request }) => {
  const r = await request.get(`/v1/admin/venues/${HOA_BINH}/seatmap`, { headers: { 'x-dev-staff': STAFF } });
  if (r.ok()) return;
  const { readFileSync } = await import('node:fs');
  const map = readFileSync(new URL('../../../tools/dev/seatmaps/nha-hat-hoa-binh.json', import.meta.url), 'utf8');
  const put = await request.put(`/v1/admin/venues/${HOA_BINH}/seatmap`, {
    headers: { 'x-dev-staff': STAFF, 'content-type': 'application/json' }, data: map,
  });
  expect(put.ok(), await put.text()).toBe(true);
});

test('event: pick a venue with a seat map, preview it, seats made at once, sections ticked and priced', async ({ page }) => {
  const refused: string[] = [];
  page.on('console', (m) => { if (/Content Security Policy|Refused to/i.test(m.text())) refused.push(m.text()); });
  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
  await page.getByRole('link', { name: '+ Tạo sự kiện' }).click();
  const slug = `e2e-chon-so-do-${Date.now()}`;
  await page.getByLabel('Tên sự kiện').fill(`E2E chọn sơ đồ ${slug.slice(-6)}`);
  await page.getByLabel('Đường dẫn').fill(slug);
  await page.getByLabel('Đơn vị tổ chức').fill('dticket e2e');
  await page.getByLabel('Giờ mở bán (giờ Việt Nam)').fill(vn(3600_000));
  await page.getByRole('button', { name: 'Tạo bản nháp' }).click();
  // the event page opens on "Tổng quan"; the tabs hold everything about the event
  await expect(page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link')).toHaveText([
    'Tổng quan', 'Thông tin', 'Thời gian & suất diễn', 'Loại vé & giá', 'Sơ đồ ghế', 'Phòng chờ', 'Giới hạn mua', 'Chống bot', 'Soát vé']);
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Thời gian & suất diễn', exact: true }).click();

  // the venue list says which seat map comes with each venue; picking one shows it
  const venue = page.getByLabel('Địa điểm & sơ đồ ghế');
  await venue.selectOption({ label: 'Nhà hát Hoà Bình · sơ đồ 272 ghế, 3 khu' });
  const preview = page.locator('.venue-preview');
  await expect(preview).toContainText('Sơ đồ ghế: Nhà hát Hoà Bình');
  await expect(preview).toContainText('VIP Khu VIP, STD Khu Thường, BC Ban công');
  await expect(preview.locator('svg')).toBeVisible();
  await expect(page.getByLabel('Tạo ghế cho suất từ sơ đồ này ngay')).toBeChecked();
  await page.getByLabel('Bắt đầu (giờ VN)').fill(vn(10 * 86_400_000));
  await page.getByLabel('Kết thúc (giờ VN)').fill(vn(10 * 86_400_000 + 2 * 3600_000));
  await page.getByRole('button', { name: 'Thêm suất' }).click();
  await expect(page.getByRole('status')).toContainText('tạo 272 ghế từ sơ đồ');

  // the show's sections, none priced yet
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Sơ đồ ghế', exact: true }).click();
  const sections = page.locator('table.sections');
  await expect(sections.locator('tbody tr')).toHaveCount(3);
  await expect(sections.locator('tr[data-section="VIP"]')).toContainText('64');
  await expect(sections.locator('tr[data-section="VIP"]')).toContainText('chưa gán');

  // two "Chọn ghế" ticket types
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Tổng quan', exact: true }).click();
  await expect(page.locator('[data-ready="seats"]')).toHaveAttribute('data-done', 'false');
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Loại vé & giá', exact: true }).click();
  for (const [code, name, price] of [['GHE-VIP', 'Ghế VIP', '1500000'], ['THUONG', 'Ghế thường', '600000']]) {
    await page.getByLabel('Tên loại vé mới').fill(name!);
    await page.getByLabel('Giá loại vé mới').fill(price!);
    await expect(page.getByLabel('Chọn chỗ trên sơ đồ')).toBeChecked(); // the show has seats: seated by default
    if (code === 'THUONG') {
      await page.getByText('Tuỳ chọn thêm').click();
      await page.getByLabel('Mã loại vé mới').fill(code);
    }
    await page.getByRole('button', { name: 'Thêm loại vé' }).click();
    await expect(page.locator(`tr[data-ticket-type="${code}"]`)).toBeVisible();
  }
  await expect(page.locator('tr[data-ticket-type="GHE-VIP"]')).toContainText('Chọn ghế'); // code made from the name

  // pick sections on the map: all start picked (none priced); click STD and BC off → only VIP
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Sơ đồ ghế', exact: true }).click();
  const map = page.locator('svg.section-map');
  await expect(map.locator('[data-section]')).toHaveCount(3);
  await map.locator('[data-section="STD"]').click();
  await map.locator('[data-section="BC"]').click();
  await expect(page.getByLabel('Chọn khu STD')).not.toBeChecked(); // the map and the table stay in step
  await expect(map.locator('[data-section="VIP"]')).toHaveAttribute('aria-pressed', 'true');
  await expect(map.locator('[data-section="BC"]')).toHaveAttribute('aria-pressed', 'false');
  await page.getByLabel('Loại vé chọn ghế').selectOption({ label: 'GHE-VIP · Ghế VIP' });
  await page.getByRole('button', { name: 'Gán', exact: true }).click();
  await expect(page.getByRole('status')).toContainText('Đã gán 64 ghế');
  await expect(sections.locator('tr[data-section="VIP"]')).toContainText('64/64');
  // assigned sections start unticked, the rest ticked
  await expect(page.getByLabel('Chọn khu VIP')).not.toBeChecked();
  await expect(page.getByLabel('Chọn khu STD')).toBeChecked();
  await page.getByLabel('Loại vé chọn ghế').selectOption({ label: 'THUONG · Ghế thường' });
  await page.getByRole('button', { name: 'Gán', exact: true }).click();
  await expect(page.getByRole('status')).toContainText('Đã gán 208 ghế');
  await expect(sections.locator('tr[data-section="BC"]')).toContainText('THUONG');
  await expect(sections.locator('tr[data-section="STD"]')).toContainText('160/160');
  await expect(page.locator('svg.section-map [data-section="BC"]')).toHaveAttribute('data-state', 'done');
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Tổng quan', exact: true }).click();
  await expect(page.locator('[data-ready="seats"]')).toHaveAttribute('data-done', 'true'); // every seat priced
  await expect(page.locator('.ov-show tr[data-ticket-type="THUONG"]')).toContainText('600.000');

  // per-account limits live in "Giới hạn mua"
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Giới hạn mua', exact: true }).click();
  await page.getByLabel('Tối đa vé / khách / suất').fill('4');
  await page.getByRole('button', { name: 'Lưu giới hạn' }).click();
  await expect(page.getByRole('status')).toContainText('Đã lưu giới hạn');
  await expect(page.getByLabel('Tối đa vé / khách / suất')).toHaveValue('4');
  await page.getByLabel('Tối đa vé mỗi đơn GHE-VIP').fill('2');
  await page.locator('tr[data-ticket-type="GHE-VIP"]').getByRole('button', { name: 'Lưu' }).click();
  await expect(page.getByRole('status')).toContainText('Đã lưu giới hạn của GHE-VIP');
  await expect(page.getByLabel('Tối đa vé mỗi đơn GHE-VIP')).toHaveValue('2');
  expect(refused).toEqual([]);
});

test('venues: add a venue; it starts without a seat map', async ({ page }) => {
  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
  await page.getByRole('navigation', { name: 'Mục chính' }).getByRole('link', { name: 'Địa điểm', exact: true }).click();
  await expect(page.locator('[data-venue="01900000-0000-7000-8000-000000000003"]')).toContainText('sơ đồ 272 ghế, 3 khu');
  const name = `E2E nhà hát ${Date.now().toString(36)}`;
  await page.getByLabel('Tên địa điểm').fill(name);
  await page.getByLabel('Tỉnh/thành').selectOption({ label: 'Đà Nẵng' });
  await page.getByRole('button', { name: 'Thêm địa điểm' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText(name);
  await expect(page.getByText('Địa điểm chưa có sơ đồ ghế.')).toBeVisible();
  await page.getByRole('link', { name: '← Địa điểm' }).click();
  await expect(page.locator('.event-row', { hasText: name })).toContainText('Đà Nẵng · không sơ đồ (vé đứng)');
});
