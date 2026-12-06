// Stop / resume an event's sale ("Hết vé", POST /v1/admin/events/{id}/stop-sale | resume-sale): which button the
// event page header shows, the in-page confirm before a stop, and the "stopped at" line of Tổng quan.

import { formatVnTime } from './format.js';
import { t } from './i18n.js';

/** The in-page question before a stop, in the page's language. */
export const stopSaleConfirm = (): string => t('sale.stopConfirm');

export interface SaleAction { path: 'stop-sale' | 'resume-sale'; label: string; ok: string; confirm?: string }

type SaleEvent = { status: string; saleStoppedAt?: string | null };

/** ON_SALE → "Ngừng bán (hết vé)" (asks first); SOLD_OUT stopped by staff → "Mở bán lại"; otherwise none. */
export function saleAction(ev: SaleEvent): SaleAction | null {
  if (ev.status === 'ON_SALE') {
    return { path: 'stop-sale', label: t('sale.stop'), ok: t('sale.stopped'), confirm: stopSaleConfirm() };
  }
  if (ev.status === 'SOLD_OUT' && ev.saleStoppedAt) return { path: 'resume-sale', label: t('sale.resume'), ok: t('sale.resumed') };
  return null;
}

/** "Đã ngừng bán lúc …" (Vietnam time) while the sale is stopped, else null. */
export function stoppedLine(ev: SaleEvent): string | null {
  return ev.status === 'SOLD_OUT' && ev.saleStoppedAt ? t('sale.stoppedAt', formatVnTime(ev.saleStoppedAt)) : null;
}
