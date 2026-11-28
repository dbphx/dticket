// Stop / resume an event's sale ("Hết vé", POST /v1/admin/events/{id}/stop-sale | resume-sale): which button the
// event page header shows, the in-page confirm before a stop, and the "stopped at" line of Tổng quan.

import { formatVnTime } from './format.js';

export const STOP_SALE_CONFIRM = 'Ngừng bán sự kiện này? Khách sẽ không đặt được vé mới; đơn đang chờ thanh toán vẫn thanh toán được.';

export interface SaleAction { path: 'stop-sale' | 'resume-sale'; label: string; ok: string; confirm?: string }

type SaleEvent = { status: string; saleStoppedAt?: string | null };

/** ON_SALE → "Ngừng bán (hết vé)" (asks first); SOLD_OUT stopped by staff → "Mở bán lại"; otherwise none. */
export function saleAction(ev: SaleEvent): SaleAction | null {
  if (ev.status === 'ON_SALE') {
    return { path: 'stop-sale', label: 'Ngừng bán (hết vé)', ok: 'Đã ngừng bán.', confirm: STOP_SALE_CONFIRM };
  }
  if (ev.status === 'SOLD_OUT' && ev.saleStoppedAt) return { path: 'resume-sale', label: 'Mở bán lại', ok: 'Đã mở bán lại.' };
  return null;
}

/** "Đã ngừng bán lúc …" (Vietnam time) while the sale is stopped, else null. */
export function stoppedLine(ev: SaleEvent): string | null {
  return ev.status === 'SOLD_OUT' && ev.saleStoppedAt ? `Đã ngừng bán lúc ${formatVnTime(ev.saleStoppedAt)}` : null;
}
