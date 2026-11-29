// @vitest-environment-options {"url": "http://localhost:8080/events/dem-nhac"}
// The event page (src/event.ts) in jsdom: the buy bar per event status, "Hết vé" when staff stopped the sale.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const html = readFileSync(resolve(__dirname, '../event.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

const base = {
  id: '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f', slug: 'dem-nhac', title: 'Đêm nhạc', summary: 'Một đêm nhạc', organizerName: 'BTC',
  saleOpensAt: '2026-11-01T03:00:00Z', coverUrl: null, coverSrcset: null, firstShowAt: '2026-12-20T12:30:00Z', minPrice: 500000,
  descriptionHtml: '', tags: [], ageMin: null,
};
const tts = (onSale: boolean) => [{ id: 'ga', code: 'GA', mode: 'GA', onSale, name: 'Vé thường', price: 500000, available: 5 }];
let ev: Record<string, unknown> = {};

beforeEach(() => {
  vi.resetModules();
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  sessionStorage.clear();
  document.body.outerHTML = bodyHtml;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    const path = new URL(url, 'http://localhost:8080').pathname;
    if (path === '/v1/events/dem-nhac') return new Response(JSON.stringify(ev), { status: 200 });
    return new Response(JSON.stringify({ error: { code: 'UNAUTHENTICATED' } }), { status: 401 });
  }));
});
afterEach(() => { vi.unstubAllGlobals(); });

async function open(): Promise<void> {
  await import('../src/event.js');
  for (let i = 0; i < 10; i++) await new Promise((r) => setTimeout(r, 0));
}
const q = (s: string) => document.querySelector(s) as HTMLElement;

describe('event page buy bar', () => {
  it('ON_SALE: "Mua vé" links on', async () => {
    ev = { ...base, status: 'ON_SALE', shows: [{ id: 's1', name: null, startsAt: '2026-12-20T12:30:00Z', venueName: 'Nhà hát', ticketTypes: tts(true) }] };
    await open();
    expect(q('#buy').getAttribute('aria-disabled')).toBeNull();
    expect(q('#buy').getAttribute('href')).not.toBeNull();
    expect(q('li[data-code="GA"] .badge').textContent).toBe('Còn 5 vé');
  });
  it("ON_SALE: \"Mua vé\" goes through the event's waiting page, never straight to the checkout (GO-API-58)", async () => {
    ev = { ...base, status: 'ON_SALE', shows: [{ id: 's1', name: null, startsAt: '2026-12-20T12:30:00Z', venueName: 'Nhà hát', ticketTypes: tts(true) }] };
    await open();
    const href = decodeURIComponent(q('#buy').getAttribute('href') ?? '');
    expect(href).toContain(`/waiting?return=/checkout/dem-nhac&event=${base.id}`);
    expect(href.startsWith('/checkout')).toBe(false);
  });
  it('SOLD_OUT (staff stopped the sale): "Hết vé", disabled, no link, every ticket type reads "Hết vé"', async () => {
    ev = { ...base, status: 'SOLD_OUT', shows: [{ id: 's1', name: null, startsAt: '2026-12-20T12:30:00Z', venueName: 'Nhà hát', ticketTypes: tts(false) }] };
    await open();
    expect(q('#buy').textContent).toBe('Hết vé');
    expect(q('#buy').getAttribute('aria-disabled')).toBe('true');
    expect(q('#buy').getAttribute('href')).toBeNull();
    expect(q('#buy-note').textContent).toBe('');
    expect(q('li[data-code="GA"] .badge').textContent).toBe('Hết vé');
    expect(q('li[data-code="GA"] .badge').classList.contains('soldout')).toBe(true);
  });
});
