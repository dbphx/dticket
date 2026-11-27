// @vitest-environment-options {"url": "http://localhost:8080/checkout/dem-nhac"}
// The checkout page itself (src/checkout.ts) in jsdom with a fake api: the Idempotency-Key across a retry,
// SEAT_UNAVAILABLE on the map, ACTIVE_ORDER_EXISTS resuming that order.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const html = readFileSync(resolve(__dirname, '../checkout.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

const SHOW = '11111111-1111-4111-8111-111111111111';
const event = {
  slug: 'dem-nhac', title: 'Đêm nhạc', status: 'ON_SALE',
  shows: [{ id: SHOW, name: null, startsAt: '2026-12-20T12:30:00Z', venueName: 'Nhà hát', ticketTypes: [
    { id: 'ga', code: 'GA', name: 'Vé thường', mode: 'GA', onSale: true, price: 500000, available: 5 },
    { id: 'vip', code: 'VIP', name: 'VIP', mode: 'SEATED', onSale: true, price: 1500000, available: null },
  ] }],
};
const seats = {
  viewBox: [0, 0, 200, 100], sections: [{ id: 'sa', code: 'A', name: 'Khu A', geometry: null, color: null }],
  seats: [
    { id: 'seat-1', sectionId: 'sa', row: 'A', number: '1', x: 20, y: 20, ticketTypeId: 'vip', status: 'available' },
    { id: 'seat-2', sectionId: 'sa', row: 'A', number: '2', x: 40, y: 20, ticketTypeId: 'vip', status: 'available' },
  ],
};
const orderView = (id: string) => ({
  orderId: id, status: 'PENDING_PAYMENT', showId: SHOW, eventSlug: 'dem-nhac',
  items: [{ ticketTypeId: 'ga', name: 'Vé thường', unitPrice: '500000' }], pricing: { total: '500000' },
  expiresAt: new Date(Date.now() + 600_000).toISOString(), payments: [], refunds: [],
});

type Answer = { status: number; body?: unknown; headers?: Record<string, string> } | 'network';
interface Sent { method: string; path: string; headers: Record<string, string>; body: unknown; cache?: RequestCache }

let orderAnswers: Answer[] = [];
let payAnswers: Answer[] = [];
let orderGet: (id: string) => unknown = (id) => orderView(id);
let takenSeats = new Set<string>();
let sent: Sent[] = [];

function json(a: Exclude<Answer, 'network'>): Response {
  return new Response(a.body === undefined ? '' : JSON.stringify(a.body), { status: a.status, headers: a.headers });
}

beforeEach(() => {
  vi.resetModules();
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  sent = [];
  orderAnswers = [];
  payAnswers = [];
  orderGet = (id) => orderView(id);
  takenSeats = new Set();
  sessionStorage.clear();
  localStorage.clear();
  sessionStorage.setItem('dt_access', 'tok');
  document.body.outerHTML = bodyHtml;
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
    const path = new URL(url, 'http://localhost:8080').pathname;
    const s: Sent = { method: init.method ?? 'GET', path, headers: init.headers as Record<string, string>, body: init.body ? JSON.parse(init.body as string) : undefined, cache: init.cache };
    sent.push(s);
    if (path === '/v1/events/dem-nhac') return json({ status: 200, body: event });
    if (path === `/v1/shows/${SHOW}/seats`) {
      const d = structuredClone(seats);
      for (const x of d.seats) if (takenSeats.has(x.id)) x.status = 'unavailable';
      return json({ status: 200, body: d });
    }
    if (path.endsWith('/payments') && s.method === 'POST') {
      const a = payAnswers.shift() ?? { status: 500, body: { error: { code: 'INTERNAL' } } };
      if (a === 'network') throw new TypeError('Failed to fetch');
      return json(a);
    }
    if (path === '/v1/me/orders' && s.method === 'POST') {
      const a = orderAnswers.shift() ?? { status: 500, body: { error: { code: 'INTERNAL' } } };
      if (a === 'network') throw new TypeError('Failed to fetch');
      return json(a);
    }
    if (path.startsWith('/v1/me/orders/') && path.endsWith('/cancel') && s.method === 'POST') {
      return json({ status: 200, body: { ...orderView(path.split('/')[4]!), status: 'CANCELLED' } });
    }
    if (path.startsWith('/v1/me/orders/') && s.method === 'GET') return json({ status: 200, body: orderGet(path.split('/').pop()!) });
    return json({ status: 404, body: { error: { code: 'NOT_FOUND' } } });
  }));
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const flush = () => new Promise((r) => setTimeout(r, 0));
async function settle(): Promise<void> { for (let i = 0; i < 10; i++) await flush(); }
const q = <T extends Element = HTMLElement>(sel: string) => document.querySelector(sel) as T;
const posts = () => sent.filter((s) => s.method === 'POST' && s.path === '/v1/me/orders');

async function open(): Promise<void> {
  await import('../src/checkout.js');
  await settle();
  expect(document.body.dataset.step).toBe('PICK');
}

function submit(): void {
  q<HTMLFormElement>('#pick').dispatchEvent(new Event('submit', { cancelable: true }));
}

describe('checkout page', () => {
  it('shows the ticket types; "Đặt vé" posts the choice with one key per intent, reused only across a retry', async () => {
    await open();
    expect(q('li[data-tt="ga"] .tt-meta').textContent).toContain('Còn 5 vé');
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    expect(q('#qty-ga').textContent).toBe('2');

    orderAnswers = ['network', { status: 503, body: { error: { code: 'INVENTORY_BUSY' } } }, { status: 409, body: { error: { code: 'SOLD_OUT' } } },
      { status: 201, body: orderView('o-1') }];
    submit();
    await settle();
    expect(q('#error').textContent).toBe('Mất kết nối. Kiểm tra mạng rồi thử lại.');
    submit();
    await settle();
    submit();
    await settle();
    expect(q('#error').textContent).toBe('Loại vé này đã bán hết.');
    // the same selection again (the event reloaded after SOLD_OUT, the choice kept): a NEW intent, a new key
    expect(q('#qty-ga').textContent).toBe('2');
    submit();
    await settle();

    const p = posts();
    expect(p).toHaveLength(4);
    const keys = p.map((x) => x.headers['idempotency-key']);
    expect(keys[1]).toBe(keys[0]); // network error → same intent, same key
    expect(keys[2]).toBe(keys[0]); // 503 → same key
    expect(p[3]!.body).toEqual(p[0]!.body); // same body …
    expect(keys[3]).not.toBe(keys[0]); // … but after SOLD_OUT (definitive) a new key: the stored refusal is not replayed
    expect(p[0]!.body).toEqual({ showId: SHOW, items: [{ ticketTypeId: 'ga', qty: 2 }] }); // no Turnstile key in this build: no token
    expect(p[0]!.headers['x-device-hash']).toMatch(/^[0-9a-f]{32}$/);
    expect(p[3]!.headers['x-device-hash']).toBe(p[0]!.headers['x-device-hash']);

    expect(document.body.dataset.step).toBe('ORDER');
    expect(document.body.dataset.result).toBe('201');
    expect(q('#order-id').textContent).toBe('o-1');
    expect(q('#countdown').textContent).toMatch(/^(10:00|09:5\d)$/);
    expect(q('#pay').textContent).toContain('500.000');
    expect(q<HTMLInputElement>('input[name="method"]:checked').value).toBe('VNPAY');
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toContain('o-1');
    expect(Object.keys(sessionStorage).filter((k) => k.startsWith('dt_intent:'))).toEqual([]);
  });

  it('sends the waiting-room admission once and keeps it after a refusal of the order itself', async () => {
    sessionStorage.setItem('dt_wr_admission', JSON.stringify({ admission: 'adm.jwt', expiresAt: new Date(Date.now() + 300_000).toISOString() }));
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 409, body: { error: { code: 'INSUFFICIENT_QUANTITY', details: { remaining: 0 } } } }, { status: 201, body: orderView('o-2') }];
    submit();
    await settle();
    expect(posts()[0]!.headers['x-admission-token']).toBe('adm.jwt');
    expect(sessionStorage.getItem('dt_wr_admission')).toContain('adm.jwt'); // kept
    // the counts are re-read past the browser cache (the detail is max-age 1 s; its copy is the refused one)
    const details = sent.filter((x) => x.path === '/v1/events/dem-nhac');
    expect(details.length).toBe(2);
    expect(details[0]!.cache).toBeUndefined();
    expect(details[1]!.cache).toBe('no-cache');
    submit();
    await settle();
    expect(posts()[1]!.headers['x-admission-token']).toBe('adm.jwt');
    expect(sessionStorage.getItem('dt_wr_admission')).toBeNull(); // used by the order
  });

  it('SEAT_UNAVAILABLE marks those seats on the map and reloads it; the others stay chosen', async () => {
    await open();
    await settle();
    const seat = (id: string) => q(`[data-seat="${id}"]`);
    seat('seat-1').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    seat('seat-2').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    expect(q('#seat-count').textContent).toBe('Đã chọn 2 ghế');
    orderAnswers = [{ status: 409, body: { error: { code: 'SEAT_UNAVAILABLE', details: { unavailableSeatIds: ['seat-2'] } } } }];
    takenSeats.add('seat-2'); // someone else holds it now: the reloaded map says so
    submit();
    await settle();
    expect(posts()[0]!.body).toEqual({ showId: SHOW, seats: ['seat-1', 'seat-2'] });
    expect(q('#error').textContent).toBe('Một số ghế vừa có người chọn. Vui lòng chọn ghế khác.');
    const maps = sent.filter((s) => s.path === `/v1/shows/${SHOW}/seats`);
    expect(maps.length).toBeGreaterThanOrEqual(2); // reloaded
    expect(maps[0]!.cache).toBeUndefined(); // the first load may come from the browser cache
    // the reload skips it: the cached map (max-age 2 s) still had seat-2 free, and redrawing from it erased the mark
    expect(maps.at(-1)!.cache).toBe('no-cache');
    expect(seat('seat-2').getAttribute('aria-disabled')).toBe('true');
    expect(seat('seat-2').getAttribute('aria-pressed')).toBe('false');
    expect(seat('seat-1').getAttribute('aria-pressed')).toBe('true');
    expect(q('#seat-count').textContent).toBe('Đã chọn 1 ghế');
  });

  it('ACTIVE_ORDER_EXISTS resumes that order', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 409, body: { error: { code: 'ACTIVE_ORDER_EXISTS', details: { orderId: 'o-old' } } } }];
    submit();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
    expect(q('#order-id').textContent).toBe('o-old');
    expect(q('#result').textContent).toBe('Bạn đang có một đơn chờ thanh toán cho suất này.');
  });

  it('nothing chosen: no request, a hint', async () => {
    await open();
    submit();
    await settle();
    expect(posts()).toHaveLength(0);
    expect(q('#error').textContent).toBe('Hãy chọn ít nhất một vé.');
  });

  it('GA and seats share the per-order limit of 10', async () => {
    const ga = event.shows[0]!.ticketTypes[0]!;
    ga.available = 20;
    try {
      await open();
      await settle();
      q(`[data-seat="seat-1"]`).dispatchEvent(new MouseEvent('click', { bubbles: true }));
      for (let i = 0; i < 12; i++) q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
      expect(q('#qty-ga').textContent).toBe('9'); // 9 GA + 1 seat = 10
      expect(q<HTMLButtonElement>('li[data-tt="ga"] .more').disabled).toBe(true);
      q(`[data-seat="seat-2"]`).dispatchEvent(new MouseEvent('click', { bubbles: true }));
      expect(q('#seat-count').textContent).toBe('Đã chọn 1 ghế'); // refused: the order is full
      expect(q('#result').textContent).toBe('Mỗi đơn tối đa 10 vé (gồm cả vé đứng và ghế).');
    } finally {
      ga.available = 5;
    }
  });

  it('a pay URL off the allowed hosts: no redirect, no second attempt', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-9') }];
    submit();
    await settle();
    payAnswers = [{ status: 200, body: { attemptId: 'a', payUrl: 'https://evil.example/pay', amount: '500000', expiresAt: '2026-12-01T00:00:00Z' } }];
    q<HTMLButtonElement>('#pay').click();
    await settle();
    expect(q('#error').textContent).toContain('không được phép');
    expect(q<HTMLButtonElement>('#pay').disabled).toBe(true);
    q<HTMLButtonElement>('#pay').click();
    await settle();
    expect(sent.filter((x) => x.path.endsWith('/payments'))).toHaveLength(1);
  });

  it('pay: a gateway create error (502 PAYMENT_PROVIDER_UNAVAILABLE) → the next click is a new intent (new key)', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-8') }];
    submit();
    await settle();
    payAnswers = [
      { status: 502, body: { error: { code: 'PAYMENT_PROVIDER_UNAVAILABLE' } } },
      { status: 200, body: { attemptId: 'a2', payUrl: '/v1/payments/mock/pay?ref=X', amount: '500000', expiresAt: '2026-12-01T00:00:00Z' } },
    ];
    q<HTMLButtonElement>('#pay').click();
    await settle();
    expect(q('#error').textContent).toContain('Cổng thanh toán');
    expect(q<HTMLButtonElement>('#pay').disabled).toBe(false);
    q<HTMLButtonElement>('#pay').click();
    await settle();
    const keys = sent.filter((x) => x.path.endsWith('/payments')).map((x) => x.headers['idempotency-key']);
    expect(keys).toHaveLength(2);
    expect(keys[0]).not.toBe(keys[1]);
  });

  it('pay: 429 keeps "Thanh toán" off for Retry-After', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
    try {
      await import('../src/checkout.js');
      for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
      q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
      orderAnswers = [{ status: 201, body: orderView('o-7') }];
      submit();
      for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
      payAnswers = [{ status: 429, body: { error: { code: 'RATE_LIMITED' } }, headers: { 'retry-after': '5' } }];
      q<HTMLButtonElement>('#pay').click();
      for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
      expect(q('#error').textContent).toContain('5 giây');
      expect(q<HTMLButtonElement>('#pay').disabled).toBe(true);
      await vi.advanceTimersByTimeAsync(4_900);
      expect(q<HTMLButtonElement>('#pay').disabled).toBe(true);
      await vi.advanceTimersByTimeAsync(200);
      expect(q<HTMLButtonElement>('#pay').disabled).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it('a stored order that expired meanwhile: back to choosing tickets', async () => {
    sessionStorage.setItem('dt_order:dem-nhac', JSON.stringify({ orderId: 'o-old', status: 'PENDING_PAYMENT' }));
    orderGet = (id) => ({ ...orderView(id), status: 'EXPIRED' });
    await open(); // asserts data-step PICK
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toBeNull();
  });

  it('cancel: back to choosing; the counts and the seat map are re-read past the browser cache', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-1') }];
    submit();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
    const before = sent.length;
    q<HTMLButtonElement>('#cancel').click();
    await settle();
    expect(document.body.dataset.step).toBe('PICK');
    expect(document.body.dataset.result).toBe('CANCELLED');
    const after = sent.slice(before);
    expect(after.some((x) => x.method === 'POST' && x.path === '/v1/me/orders/o-1/cancel')).toBe(true);
    // our cancel changed the counts: a cached copy (max-age 1 s) would show the tickets still taken
    const detail = after.filter((x) => x.path === '/v1/events/dem-nhac');
    expect(detail).toHaveLength(1);
    expect(detail[0]!.cache).toBe('no-cache');
    const maps = after.filter((x) => x.path === `/v1/shows/${SHOW}/seats`);
    expect(maps.length).toBeGreaterThanOrEqual(1);
    expect(maps.every((x) => x.cache === 'no-cache')).toBe(true);
  });
});
