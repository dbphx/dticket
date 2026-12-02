import { readFileSync } from 'node:fs';
import { expect, test } from '@playwright/test';
import { createSaleEvent } from '../../../e2e/checkout-fixtures.js';

// "Soát vé" tab (GO-API-102): a gate, a device with its enroll code + QR, the live numbers, the CSV downloads.
// Needs `pnpm full:up` (ticketing behind the backoffice listener :8081; the fixture adds a venue over psql).
test('admin checkin: create a gate and a device, see the enroll code, download both CSVs, revoke', async ({ page }) => {
  const ev = await createSaleEvent({ ga: { capacity: 50 }, slugPrefix: 'e2e-admin-checkin' });
  await page.goto('/backoffice/');
  await page.getByRole('button', { name: 'Dùng mã dev' }).click();
  await page.getByRole('button', { name: 'Đăng nhập' }).click();
  await expect(page.getByRole('heading', { name: 'Sự kiện của tôi' })).toBeVisible();
  page.on('dialog', (d) => { throw new Error(`no window dialogs: ${d.message()}`); });

  await page.goto(`/backoffice/#/events/${ev.eventId}`);
  await page.getByRole('navigation', { name: 'Quản lý sự kiện' }).getByRole('link', { name: 'Soát vé', exact: true }).click();
  await expect(page.getByRole('region', { name: 'Soát vé' })).toBeVisible();

  // a gate (all ticket types: nothing ticked)
  await page.getByLabel('Tên cổng').fill('Cổng A');
  await page.getByRole('button', { name: 'Thêm cổng' }).click();
  await expect(page.locator('[data-gate]').filter({ hasText: 'Cổng A' })).toBeVisible();

  // a device: its code (8 chars) and QR
  await page.getByLabel('Nhãn thiết bị').fill('A-01');
  await page.getByRole('button', { name: 'Thêm thiết bị' }).click();
  const code = (await page.locator('[data-enroll-code]').textContent())!.trim();
  expect(code).toMatch(/^[0-9A-Z]{8}$/);
  await expect(page.locator('[data-enroll] svg[data-qr]')).toHaveAttribute('data-qr', `DTENROLL:${code}`);
  await expect(page.locator('[data-countdown]')).toContainText('14:');
  const row = page.locator('[data-device]').filter({ hasText: 'A-01' });
  await expect(row).toContainText('Chờ ghép máy');
  await expect(row.locator('[data-online]')).toHaveAttribute('data-online', 'false');

  // live numbers: nothing scanned yet
  await expect(page.locator('[data-stats]')).toContainText('0 / 0 vé đã vào');

  // CSV downloads (staff header, Blob + link): header rows
  const dl = async (name: string) => {
    const [d] = await Promise.all([page.waitForEvent('download'), page.getByRole('button', { name }).click()]);
    return readFileSync((await d.path())!, 'utf8');
  };
  const att = await dl('Tải danh sách khách (CSV)');
  expect(att.replace(/^﻿/, '').split('\n')[0]).toContain('ticket_code');
  const scans = await dl('Tải lịch sử quét (CSV)');
  expect(scans.replace(/^﻿/, '').split('\n')[0]).toContain('scan_id');

  // revoke asks in the page
  await row.getByRole('button', { name: 'Thu hồi' }).click();
  const warn = page.locator('[data-warn="revoke"]');
  await expect(warn).toContainText('Thu hồi thiết bị A-01? Máy sẽ không quét được nữa.');
  await warn.getByRole('button', { name: 'Thu hồi' }).click();
  await expect(row).toContainText('Đã thu hồi');
});
