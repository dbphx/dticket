import { describe, expect, it } from 'vitest';
import { STOP_SALE_CONFIRM, saleAction, stoppedLine } from '../src/sale.js';

describe('stop / resume sale ("Hết vé") on the event page header', () => {
  it('ON_SALE offers "Ngừng bán (hết vé)" with the in-page confirm', () => {
    expect(saleAction({ status: 'ON_SALE', saleStoppedAt: null })).toEqual({ path: 'stop-sale', label: 'Ngừng bán (hết vé)',
      ok: 'Đã ngừng bán.', confirm: STOP_SALE_CONFIRM });
    expect(STOP_SALE_CONFIRM).toBe('Ngừng bán sự kiện này? Khách sẽ không đặt được vé mới; đơn đang chờ thanh toán vẫn thanh toán được.');
  });
  it('a stopped SOLD_OUT offers "Mở bán lại" with no confirm', () => {
    expect(saleAction({ status: 'SOLD_OUT', saleStoppedAt: '2026-11-28T03:00:00Z' }))
      .toEqual({ path: 'resume-sale', label: 'Mở bán lại', ok: 'Đã mở bán lại.' });
  });
  it('other states (and a SOLD_OUT not set by staff) offer nothing', () => {
    for (const status of ['DRAFT', 'PUBLISHED', 'SOLD_OUT', 'ENDED', 'CANCELLED']) expect(saleAction({ status, saleStoppedAt: null })).toBeNull();
    expect(saleAction({ status: 'CANCELLED', saleStoppedAt: '2026-11-28T03:00:00Z' })).toBeNull();
  });
  it('Tổng quan: "Đã ngừng bán lúc …" in Vietnam time while stopped', () => {
    expect(stoppedLine({ status: 'SOLD_OUT', saleStoppedAt: '2026-11-28T03:05:00Z' })).toMatch(/^Đã ngừng bán lúc .*10:05/);
    expect(stoppedLine({ status: 'ON_SALE', saleStoppedAt: null })).toBeNull();
  });
});
