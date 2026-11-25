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
  it('PAID → success, the order memo of the event is cleared', async () => {
    view = { ...base, status: 'PAID' };
    await open();
    expect(document.body.dataset.state).toBe('PAID');
    expect(q('h1').textContent).toBe('Thanh toán thành công');
    expect(q('#order-id').textContent).toBe(ID);
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toBeNull();
    expect(q('#pay-again').hidden).toBe(true);
  });
  it('EXPIRED with a refund → the expiry message and "đã hoàn tiền"', async () => {
    view = { ...base, status: 'EXPIRED', refunds: [{ kind: 'LATE_PAYMENT', status: 'SUCCEEDED' }] };
    await open();
    expect(document.body.dataset.state).toBe('EXPIRED');
    expect(q('h1').textContent).toBe('Đơn đã hết hạn giữ chỗ');
    expect(q('#refund').hidden).toBe(false);
    expect(q('#refund').textContent).toBe('Khoản thanh toán của bạn đã được hoàn tiền.');
  });
  it('CANCELLED without a refund → no refund line', async () => {
    view = { ...base, status: 'CANCELLED' };
    await open();
    expect(document.body.dataset.state).toBe('CANCELLED');
    expect(q('#refund').hidden).toBe(true);
  });
  it('a failed attempt while pending → "pay again" back to the checkout', async () => {
    view = { ...base, status: 'PENDING_PAYMENT', payments: [{ attemptId: 'a', method: 'MOCK', status: 'FAILED' }] };
    await open();
    expect(document.body.dataset.state).toBe('FAILED');
    expect(q('#pay-again').hidden).toBe(false);
    expect(q('#pay-again').getAttribute('href')).toBe('/checkout/dem-nhac');
  });
});
