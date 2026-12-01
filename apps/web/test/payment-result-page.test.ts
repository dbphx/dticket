// @vitest-environment-options {"url": "http://localhost:8080/payment-result?orderId=0b7c2a1e-1111-4111-8111-111111111111"}
// The result page (src/payment-result.ts) in jsdom: what it shows per order status.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const html = readFileSync(resolve(__dirname, '../payment-result.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');
const ID = '0b7c2a1e-1111-4111-8111-111111111111';

let view: Record<string, unknown> = {};

beforeEach(() => {
  vi.resetModules();
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  sessionStorage.clear();
  sessionStorage.setItem('dt_access', 'tok');
  sessionStorage.setItem('dt_order:dem-nhac', JSON.stringify({ orderId: ID, status: 'PENDING_PAYMENT' }));
  document.body.outerHTML = bodyHtml;
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify(view), { status: 200 })));
});
afterEach(() => { vi.unstubAllGlobals(); });

async function open(): Promise<void> {
  await import('../src/payment-result.js');
  for (let i = 0; i < 10; i++) await new Promise((r) => setTimeout(r, 0));
}
const q = (s: string) => document.querySelector(s) as HTMLElement;
const base = { orderId: ID, eventSlug: 'dem-nhac', payments: [], refunds: [] };

describe('payment result page', () => {
  it('PAID → success, the order memo of the event and the waiting-room admission are cleared', async () => {
    view = { ...base, status: 'PAID' };
    sessionStorage.setItem('dt_wr_admission', JSON.stringify({ admission: 'adm.jwt', expiresAt: new Date(Date.now() + 300_000).toISOString() }));
    await open();
    expect(sessionStorage.getItem('dt_wr_admission')).toBeNull();
    expect(document.body.dataset.state).toBe('PAID');
    expect(q('h1').textContent).toBe('Thanh toán thành công');
    expect(q('#order-id').textContent).toBe(ID);
    expect(q('#order-status').textContent).toBe('ĐÃ THANH TOÁN'); // translated, never the raw status
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toBeNull();
    expect(q('#pay-again').hidden).toBe(true);
    // the tickets: "Xem vé" → Vé của tôi
    expect(q('#to-tickets').hidden).toBe(false);
    expect(q('#to-tickets').getAttribute('href')).toBe('/tickets');
    expect(q('#to-tickets').textContent).toBe('Xem vé');
  });
  it('PAID with a buyer e-mail says where the tickets go; without one, that they are in the order', async () => {
    view = { ...base, status: 'PAID', buyerEmail: 'buyer@example.com' };
    await open();
    expect(q('#detail').textContent).toContain('Vé sẽ được gửi tới email buyer@example.com.');
    vi.resetModules();
    document.body.outerHTML = bodyHtml;
    view = { ...base, status: 'PAID', buyerEmail: null };
    await open();
    expect(q('#detail').textContent).toContain('Bạn có thể xem vé trong đơn hàng.');
    expect(q('#detail').textContent).not.toContain('email');
  });
  it('EXPIRED with a refund → the expiry message and "đã hoàn tiền"', async () => {
    view = { ...base, status: 'EXPIRED', refunds: [{ kind: 'LATE_PAYMENT', status: 'SUCCEEDED' }] };
    await open();
    expect(document.body.dataset.state).toBe('EXPIRED');
    expect(q('h1').textContent).toBe('Đơn đã hết hạn giữ chỗ');
    expect(q('#refund').hidden).toBe(false);
    expect(q('#refund').textContent).toBe('Khoản thanh toán của bạn đã được hoàn tiền.');
    expect(q('#order-status').textContent).toBe('HẾT HẠN');
  });
  it('CANCELLED without a refund → no refund line', async () => {
    view = { ...base, status: 'CANCELLED' };
    sessionStorage.setItem('dt_wr_admission', JSON.stringify({ admission: 'adm.jwt', expiresAt: new Date(Date.now() + 300_000).toISOString() }));
    await open();
    expect(document.body.dataset.state).toBe('CANCELLED');
    expect(sessionStorage.getItem('dt_wr_admission')).toContain('adm.jwt'); // not paid: it may order again
    expect(q('#refund').hidden).toBe(true);
    expect(q('#to-tickets').hidden).toBe(true);
  });
  it('a failed attempt while pending → "pay again" back to the checkout', async () => {
    view = { ...base, status: 'PENDING_PAYMENT', payments: [{ attemptId: 'a', method: 'MOCK', status: 'FAILED' }] };
    await open();
    expect(document.body.dataset.state).toBe('FAILED');
    expect(q('#pay-again').hidden).toBe(false);
    expect(q('#pay-again').getAttribute('href')).toBe('/checkout/dem-nhac');
  });

  it('an eventSlug that is not a slug never becomes a link', async () => {
    view = { ...base, eventSlug: '../../evil?x=1', status: 'PENDING_PAYMENT', payments: [{ attemptId: 'a', method: 'MOCK', status: 'FAILED' }] };
    await open();
    expect(document.body.dataset.state).toBe('FAILED');
    expect(q('#pay-again').hidden).toBe(true);
    expect(q('#to-event').hidden).toBe(true);
    expect(document.querySelector('a[href*="evil"]')).toBeNull();
  });

  it('2 minutes without one answer → the "waiting for the gateway" message, never "pay again"', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch'); }));
      await import('../src/payment-result.js');
      await vi.advanceTimersByTimeAsync(125_000);
      expect(document.body.dataset.state).toBe('NO_ANSWER');
      expect(q('h1').textContent).toBe('Đang chờ cổng thanh toán xác nhận');
      expect(q('#detail').textContent).toContain('không cần thanh toán lại');
      expect(q('#pay-again').hidden).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });
});
