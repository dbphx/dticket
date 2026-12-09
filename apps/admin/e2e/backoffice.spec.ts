import { fileURLToPath } from 'node:url';
import { expect, test } from '@playwright/test';
import { CDN_URL, EDGE_URL } from '../../waiting-page/e2e/helpers.js';

// Backoffice event management (apps/admin, api /v1/admin/*): a staff member creates an event, a show and a
// GA ticket type, uploads a cover (presigned PUT to the object store's upload bucket, processed, served by the CDN :8090), publishes it and
// opens the sale; the buyer site lists it with the price. Then the link (slug) changes: the list shows the
// thumbnail, and the old public URL lands on the new one (301). Titles are user input: the public page must show
// them as text. Needs the media services (s3, s3-init, cdn) of docker-compose.yml.
const COVER = fileURLToPath(new URL('../../../infra/s3/seed/media/2026/01/01900000-0000-7000-8000-000000000031.jpg', import.meta.url));
const p2 = (n: number) => String(n).padStart(2, '0');
/** A datetime-local value in Vietnam time, `ms` from now. */
function vn(ms: number): string {
  const d = new Date(Date.now() + ms + 7 * 3600_000);
  return `${d.getUTCFullYear()}-${p2(d.getUTCMonth() + 1)}-${p2(d.getUTCDate())}T${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}`;
}

test('backoffice: create, schedule, price, publish, open the sale; the public page shows it; cancel', async ({ page }) => {
  const slug = `e2e-backoffice-${Date.now()}`;
  const title = `E2E <b>Đêm nhạc</b> ${slug.slice(-6)}`;

  // strict CSP on the backoffice listener: nothing may be refused
  const refused: string[] = [];
  page.on('console', (m) => { if (/Content Security Policy|Refused to/i.test(m.text())) refused.push(m.text()); });
  await page.goto('/backoffice/');
  await expect(page).toHaveURL(/#\/login$/);
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
  await expect(page.getByRole('heading', { name: 'Sự kiện của tôi' })).toBeVisible();

  // 1. create the draft
  await page.getByRole('link', { name: '+ Tạo sự kiện' }).click();
  await page.getByLabel('Tên sự kiện').fill(title);
  await page.getByLabel('Đường dẫn').fill(slug);
  await page.getByLabel('Đơn vị tổ chức').fill('dticket e2e');
  await page.getByLabel('Giờ mở bán (giờ Việt Nam)').fill(vn(3600_000));
  await page.getByRole('button', { name: 'Tạo bản nháp' }).click();
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'DRAFT');

  // publishing a draft without a show is refused, with the reason
  await page.getByRole('button', { name: 'Xuất bản' }).click();
  await expect(page.getByRole('alert')).toContainText('suất diễn');

  // 2. a show and a GA ticket type
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Thời gian & suất diễn', exact: true }).click();
  // a standing (GA) venue: no seat map comes with it
  await page.getByLabel('Địa điểm & sơ đồ ghế').selectOption({ label: 'Nhà thi đấu Phú Thọ · không sơ đồ (vé đứng)' });
  await expect(page.locator('.venue-preview')).toContainText('chưa có sơ đồ ghế');
  await page.getByLabel('Bắt đầu (giờ VN)').fill(vn(7 * 86_400_000));
  await page.getByLabel('Kết thúc (giờ VN)').fill(vn(7 * 86_400_000 + 3 * 3600_000));
  await page.getByRole('button', { name: 'Thêm suất' }).click();
  await expect(page.getByRole('status')).toContainText('Đã thêm suất diễn');
  // the checklist ("Tổng quan") says what is missing before publishing
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Tổng quan', exact: true }).click();
  await expect(page.locator('[data-ready="show"]')).toHaveAttribute('data-done', 'true');
  await expect(page.locator('[data-ready="tickets"]')).toHaveAttribute('data-done', 'false');
  await page.locator('[data-ready="tickets"]').getByRole('link', { name: 'Làm ngay' }).click(); // → "Loại vé & giá"
  await expect(page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Loại vé & giá' })).toHaveAttribute('aria-current', 'page');
  await page.getByLabel('Tên loại vé mới').fill('Vé đứng');
  await page.getByLabel('Giá loại vé mới').fill('500000');
  await expect(page.getByLabel('Giá loại vé mới')).toHaveValue('500.000'); // grouped while typing
  await expect(page.getByLabel('Vé đứng / không chọn chỗ')).toBeChecked(); // no seat map at this venue
  await expect(page.getByLabel('Chọn chỗ trên sơ đồ')).toBeDisabled();
  await page.getByLabel('Sức chứa loại vé mới').fill('200');
  await page.getByText('Tuỳ chọn thêm').click();
  await expect(page.getByLabel('Mã loại vé mới')).toHaveValue('VE-DUNG'); // made from the name
  await page.getByLabel('Mã loại vé mới').fill('GA');
  await page.getByRole('button', { name: 'Thêm loại vé' }).click();
  const row = page.locator('tr[data-ticket-type="GA"]');
  await expect(row).toBeVisible();
  await expect(row).toContainText('500.000');

  // capacity below what is held + sold is refused by the api (nothing held here: lower it, then restore)
  await row.getByLabel('Sức chứa GA').fill('150');
  await row.getByRole('button', { name: 'Lưu' }).click();
  await expect(page.getByRole('status')).toContainText('Đã lưu loại vé GA');

  // publishing needs a cover (01 §1.3): pick a file → uploaded, processed, previewed, saved
  await page.getByRole('button', { name: 'Xuất bản' }).click();
  await expect(page.getByRole('alert')).toContainText('ảnh bìa');
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Thông tin', exact: true }).click();
  await page.getByLabel('Chọn ảnh bìa').setInputFiles(COVER);
  await expect(page.locator('#flash').getByRole('status')).toContainText('Đã cập nhật ảnh bìa', { timeout: 40_000 });
  const preview = page.locator('img[data-cover]');
  await expect(preview).toBeVisible();
  await expect(preview).toHaveAttribute('src', new RegExp(`^${CDN_URL}/media/\\d{4}/\\d{2}/[0-9a-f-]{36}_w960\\.jpg$`));
  // the preview has srcset + sizes="480px": its naturalWidth is density-corrected (candidate width / 480 px slot),
  // so it is not the file's width. Decode the files themselves: the w960 key is 960 px wide, and the candidate
  // the browser loaded has the width its name says.
  const widths = await preview.evaluate((img: HTMLImageElement) => {
    const probe = (src: string) => new Promise<[string, number]>((resolve, reject) => {
      const p = new Image();
      p.onload = () => resolve([src, p.naturalWidth]);
      p.onerror = () => reject(new Error(`${src} did not load`));
      p.src = src;
    });
    return Promise.all([probe(img.getAttribute('src')!), probe(img.currentSrc)]);
  });
  expect(widths[0][1]).toBe(960);
  expect(widths[1][0]).toMatch(/_w(480|960)\.jpg$/);
  expect(widths[1][1]).toBe(Number(/_w(\d+)\.jpg$/.exec(widths[1][0])![1]));

  // 3. publish, open the sale
  await page.getByRole('button', { name: 'Xuất bản' }).click();
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'PUBLISHED');
  await page.getByRole('button', { name: 'Mở bán ngay' }).click();
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'ON_SALE');

  // "Xem trang công khai" opens the buyer site (:8080), not the backoffice (:8081)
  await expect(page.getByRole('link', { name: 'Xem trang công khai' })).toHaveAttribute('href', `${EDGE_URL}/events/${slug}`);
  // the list shows it under "Đang bán"
  await page.getByRole('link', { name: '← Sự kiện của tôi' }).click();
  await page.getByRole('link', { name: 'Đang bán' }).click();
  await expect(page.locator(`[data-event="${slug}"]`)).toBeVisible();

  // buyer site: the title as text (no markup), the price
  const pub = await page.context().newPage();
  await pub.goto(`${EDGE_URL}/events/${slug}`); // the buyer edge
  await expect(pub.getByText(title).first()).toBeVisible();
  await expect(pub.locator('b', { hasText: 'Đêm nhạc' })).toHaveCount(0);
  await expect(pub.locator('body')).toContainText('500.000');
  await pub.close();

  // 4. change the link of the published event: the old one redirects (01 §1.5)
  const moved = `${slug}-moi`;
  await page.locator(`[data-event="${slug}"]`).getByRole('link', { name: 'Quản lý' }).click();
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Thông tin', exact: true }).click();
  await expect(page.locator('[data-slug-hint]')).toHaveText('Đổi link sẽ chuyển hướng link cũ sang link mới.');
  await page.getByLabel('Đường dẫn').fill(moved);
  page.once('dialog', (d) => void d.accept());
  await page.getByRole('button', { name: 'Lưu thông tin' }).click();
  await expect(page.locator('#flash').getByRole('status')).toContainText('Đã lưu');
  await expect(page.getByLabel('Đường dẫn')).toHaveValue(moved);
  // the list shows the cover thumbnail (the CDN's w480)
  await page.getByRole('link', { name: '← Sự kiện của tôi' }).click();
  const thumb = page.locator(`[data-event="${moved}"] img[data-thumb]`);
  await expect(thumb).toBeVisible();
  await expect(thumb).toHaveAttribute('src', /_w480\.jpg$/);
  // another buyer's old link lands on the new one, with the cover. A new browser context: this one fetched the
  // detail under the old slug above, and the api lets browsers keep it for 1 s (Cache-Control max-age=1), so
  // the same browser may still show the old copy for that second (by design, not a redirect failure)
  const other = await page.context().browser()!.newContext({ locale: 'vi-VN' });
  const old = await other.newPage();
  await old.goto(`${EDGE_URL}/events/${slug}`);
  await expect(old).toHaveURL(`${EDGE_URL}/events/${moved}`);
  await expect(old.getByText(title).first()).toBeVisible();
  await expect(old.locator('img#cover')).toHaveAttribute('src', /_w960\.jpg$/);
  await other.close();

  // cancel (keeps the shared dev catalog clean: cancelled events are not listed)
  await page.locator(`[data-event="${moved}"]`).getByRole('link', { name: 'Quản lý' }).click();
  await page.getByRole('button', { name: 'Huỷ sự kiện…' }).click();
  await page.getByPlaceholder('Lý do huỷ').fill('e2e dọn dẹp');
  await page.getByRole('button', { name: 'Xác nhận huỷ' }).click();
  await expect(page.locator('h1 [data-status]')).toHaveAttribute('data-status', 'CANCELLED');
  expect(refused, 'CSP violations').toEqual([]);
});

test('backoffice: without staff sign-in the admin api answers 401', async ({ request }) => {
  expect((await request.get('/v1/admin/events')).status()).toBe(401);
});
