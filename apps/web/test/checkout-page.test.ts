// @vitest-environment-options {"url": "http://localhost:8080/checkout/dem-nhac"}
// The checkout page itself (src/checkout.ts) in jsdom with a fake api: the Idempotency-Key across a retry,
// SEAT_UNAVAILABLE on the map, ACTIVE_ORDER_EXISTS resuming that order.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { formatDateTime } from '../src/format.js';

const nav = vi.hoisted(() => ({ to: [] as string[] }));
vi.mock('../src/go.js', () => ({ go: { replace: (u: string) => { nav.to.push(u); }, assign: (u: string) => { nav.to.push(u); } } }));

const html = readFileSync(resolve(__dirname, '../checkout.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

const SHOW = '11111111-1111-4111-8111-111111111111';
const EV = '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f';
/** An admission of this event's own queue (qid = event id): the only kind this checkout uses. */
const ADM = `h.${btoa(JSON.stringify({ qid: EV })).replace(/=+$/, '')}.sig`;
const event = {
  id: EV, slug: 'dem-nhac', title: 'Đêm nhạc', status: 'ON_SALE',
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
  expiresAt: new Date(Date.now() + 600_000).toISOString(), payments: [], refunds: [], buyerEmail: 'buyer@example.com',
});

type Answer = { status: number; body?: unknown; headers?: Record<string, string> } | 'network' | 'hang';
interface Sent { method: string; path: string; search: string; headers: Record<string, string>; body: unknown; cache?: RequestCache }

let orderAnswers: Answer[] = [];
let eventBody: unknown = event;
let payAnswers: Answer[] = [];
let orderGet: (id: string) => unknown = (id) => orderView(id);
let takenSeats = new Set<string>();
let sent: Sent[] = [];
let me: Record<string, unknown> = { fullName: 'Nguyễn A', phone: '0901234567', email: null, emailVerified: false };
let releaseAnswer: Answer = { status: 204 };
let patchAnswer: Answer = { status: 200, body: {} };
/** An order POST answered 'hang' waits for this (the test calls it with the real answer). */
let answerHung: ((a: Exclude<Answer, 'network' | 'hang'>) => void) | null = null;

function json(a: Exclude<Answer, 'network' | 'hang'>): Response {
  return new Response(a.body === undefined ? '' : JSON.stringify(a.body), { status: a.status, headers: a.headers });
}

// each test imports the page anew; the 1 s repaint of an earlier import would still run (and read this
// test's DOM by id), so every interval a test starts is stopped after it
const intervals: ReturnType<typeof setInterval>[] = [];
const realSetInterval = globalThis.setInterval;
// and the window listeners of an earlier import (popstate, beforeunload …) would still answer this test's events
const winListeners: [string, EventListenerOrEventListenerObject][] = [];
const realAdd = window.addEventListener.bind(window);

beforeEach(() => {
  vi.resetModules();
  window.addEventListener = ((type: string, fn: EventListenerOrEventListenerObject, o?: AddEventListenerOptions | boolean) => {
    winListeners.push([type, fn]);
    realAdd(type, fn, o);
  }) as typeof window.addEventListener;
  history.replaceState(null, '', location.href);
  vi.stubGlobal('setInterval', ((fn: () => void, ms?: number) => {
    const id = realSetInterval(fn, ms);
    intervals.push(id);
    return id;
  }) as typeof setInterval);
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  sent = [];
  nav.to = [];
  patchAnswer = { status: 200, body: {} };
  me = { fullName: 'Nguyễn A', phone: '0901234567', email: null, emailVerified: false };
  orderAnswers = [];
  eventBody = event;
  payAnswers = [];
  orderGet = (id) => orderView(id);
  takenSeats = new Set();
  releaseAnswer = { status: 204 };
  sessionStorage.clear();
  localStorage.clear();
  sessionStorage.setItem('dt_access', 'tok');
  document.body.outerHTML = bodyHtml;
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
    const u = new URL(url, 'http://localhost:8080');
    const path = u.pathname;
    const s: Sent = { method: init.method ?? 'GET', path, search: u.search, headers: init.headers as Record<string, string>, body: init.body ? JSON.parse(init.body as string) : undefined, cache: init.cache };
    sent.push(s);
    if (path === '/v1/events/dem-nhac') return json({ status: 200, body: eventBody });
    if (path === `/v1/shows/${SHOW}/seats`) {
      const d = structuredClone(seats);
      for (const x of d.seats) if (takenSeats.has(x.id)) x.status = 'unavailable';
      return json({ status: 200, body: d });
    }
    if (path.endsWith('/payments') && s.method === 'POST') {
      const a = payAnswers.shift() ?? { status: 500, body: { error: { code: 'INTERNAL' } } };
      if (a === 'network' || a === 'hang') throw new TypeError('Failed to fetch');
      return json(a);
    }
    if (path === '/wr/v1/release' && s.method === 'POST') {
      if (releaseAnswer === 'network' || releaseAnswer === 'hang') throw new TypeError('Failed to fetch');
      return json(releaseAnswer);
    }
    if (path === '/v1/me/orders' && s.method === 'POST') {
      const a = orderAnswers.shift() ?? { status: 500, body: { error: { code: 'INTERNAL' } } };
      if (a === 'network') throw new TypeError('Failed to fetch');
      if (a === 'hang') return json(await new Promise<Exclude<Answer, 'network' | 'hang'>>((r) => { answerHung = r; }));
      return json(a);
    }
    if (path.startsWith('/v1/me/orders/') && path.endsWith('/cancel') && s.method === 'POST') {
      return json({ status: 200, body: { ...orderView(path.split('/')[4]!), status: 'CANCELLED' } });
    }
    if (path === '/v1/me' && s.method === 'PATCH') {
      if (patchAnswer === 'network') throw new TypeError('Failed to fetch');
      if (patchAnswer === 'hang') return new Promise<Response>(() => {});
      return json(patchAnswer);
    }
    if (path === '/v1/me' && s.method === 'GET') return json({ status: 200, body: me });
    if (path.startsWith('/v1/me/orders/') && s.method === 'GET') return json({ status: 200, body: orderGet(path.split('/').pop()!) });
    return json({ status: 404, body: { error: { code: 'NOT_FOUND' } } });
  }));
});

afterEach(() => {
  window.dispatchEvent(new Event('pagehide')); // a Back-out's safety timer must not fire into the next test
  Object.defineProperty(document, 'referrer', { value: '', configurable: true });
  for (const id of intervals.splice(0)) clearInterval(id);
  for (const [type, fn] of winListeners.splice(0)) window.removeEventListener(type, fn);
  window.addEventListener = realAdd;
  vi.restoreAllMocks();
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
    sessionStorage.setItem('dt_wr_admission', JSON.stringify({ admission: ADM, expiresAt: new Date(Date.now() + 300_000).toISOString() }));
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 409, body: { error: { code: 'INSUFFICIENT_QUANTITY', details: { remaining: 0 } } } }, { status: 201, body: orderView('o-2') }];
    submit();
    await settle();
    expect(posts()[0]!.headers['x-admission-token']).toBe(ADM);
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(ADM); // kept
    // the counts are re-read past the browser cache (the detail is max-age 1 s; its copy is the refused one)
    const details = sent.filter((x) => x.path === '/v1/events/dem-nhac');
    expect(details.length).toBe(2);
    expect(details[0]!.cache).toBeUndefined();
    expect(details[1]!.cache).toBe('no-cache');
    submit();
    await settle();
    expect(posts()[1]!.headers['x-admission-token']).toBe(ADM);
    // kept after the order too: the guard's hold budget lets it order again after a cancel
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(ADM);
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

  // GO-API-124 review round 1: this waiting-room turn already has an order (one admission, one live order):
  // the 409 names it, and the checkout opens it like ACTIVE_ORDER_EXISTS
  it('ADMISSION_USED resumes the admission\'s order', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 409, body: { error: { code: 'ADMISSION_USED', details: { orderId: 'o-adm' } } } }];
    submit();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
    expect(q('#order-id').textContent).toBe('o-adm');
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

  it('the e-mail field: prefilled from the order, else the account; empty / bad blocks "Thanh toán"; the request carries it', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: { ...orderView('o-7'), buyerEmail: null } }];
    me = { fullName: 'Nguyễn A', phone: '0901234567', email: 'acct@example.com', emailVerified: true };
    submit();
    await settle();
    const input = q<HTMLInputElement>('#buyer-email');
    expect(input.value).toBe('acct@example.com');
    expect(input.type).toBe('email');
    expect(input.autocomplete).toBe('email');
    expect(input.required).toBe(true);
    expect(q('#email-lbl').textContent).toBe('Email nhận vé');
    expect(q('#email-hint').textContent).toBe('Chúng tôi gửi chi tiết vé tới email này sau khi thanh toán.');
    for (const bad of ['', 'no-at', 'a@b', 'a b@c.com', 'a@@c.com']) {
      input.value = bad;
      q<HTMLButtonElement>('#pay').click();
      await settle();
      expect(q('#email-err').hidden, bad).toBe(false);
      expect(input.getAttribute('aria-invalid')).toBe('true');
    }
    expect(sent.filter((x) => x.path.endsWith('/payments'))).toHaveLength(0);
    input.value = '  Typed@Example.com ';
    input.dispatchEvent(new Event('input'));
    expect(q('#email-err').hidden).toBe(true);
    payAnswers = [{ status: 200, body: { attemptId: 'a', payUrl: '/v1/payments/mock/pay?ref=X', amount: '500000', expiresAt: '2026-12-01T00:00:00Z' } }];
    q<HTMLButtonElement>('#pay').click();
    await settle();
    const p = sent.filter((x) => x.path.endsWith('/payments'));
    expect(p).toHaveLength(1);
    expect(p[0]!.body).toEqual({ method: 'VNPAY', buyerEmail: 'Typed@Example.com' });
  });

  it('the order\'s own e-mail wins over the account\'s', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-6') }];
    me = { fullName: 'A', phone: null, email: 'acct@example.com', emailVerified: true };
    submit();
    await settle();
    expect(q<HTMLInputElement>('#buyer-email').value).toBe('buyer@example.com');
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

const jwtOf = (claims: unknown) => `h.${btoa(JSON.stringify(claims)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')}.sig`;
function admitted(token = ADM): void {
  sessionStorage.setItem('dt_wr_admission', JSON.stringify({ admission: token, expiresAt: new Date(Date.now() + 300_000).toISOString() }));
}
const releases = () => sent.filter((x) => x.method === 'POST' && x.path === '/wr/v1/release');
const dialog = () => q('#leave-dialog');
const holdDialog = () => q('#hold-dialog');
function clickLink(sel: string): MouseEvent {
  const ev = new MouseEvent('click', { bubbles: true, cancelable: true, button: 0 });
  q(sel).dispatchEvent(ev);
  return ev;
}

// staff stop the sale ("Hết vé"): the event reads SOLD_OUT with nothing on sale
const stopped = { ...event, status: 'SOLD_OUT', shows: event.shows.map((s) => ({ ...s, ticketTypes: s.ticketTypes.map((tt) => ({ ...tt, onSale: false })) })) };

describe('checkout: the sale stopped', () => {
  it('an order refused SALES_CLOSED STOPPED says "Sự kiện đã ngừng bán." and the re-read event shows sold out', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 409, body: { error: { code: 'SALES_CLOSED', message: 'x', details: { reason: 'STOPPED' } } } }];
    eventBody = stopped;
    submit();
    await settle();
    expect(q('#error').textContent).toBe('Sự kiện đã ngừng bán.');
    expect(q('#show-one').textContent).toBe('Sự kiện đã hết vé.');
    expect(q('#show-one').dataset.state).toBe('SOLD_OUT');
    expect(q<HTMLButtonElement>('#place').disabled).toBe(true);
    expect(q('#ga-sec').hidden).toBe(true);
  });
  it('opening the checkout of a stopped event: sold out, nothing to book', async () => {
    eventBody = stopped;
    await open();
    expect(q('#show-one').textContent).toBe('Sự kiện đã hết vé.');
    expect(q<HTMLButtonElement>('#place').disabled).toBe(true);
  });
});

describe("checkout: the event's queue is not open yet (GO-API-58)", () => {
  it('SALES_CLOSED QUEUE_NOT_OPEN says when it opens and links to the event waiting page', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    const opensAt = '2026-12-01T12:15:00Z';
    orderAnswers = [{ status: 409, body: { error: { code: 'SALES_CLOSED', message: 'x',
      details: { reason: 'QUEUE_NOT_OPEN', prequeueAt: '2026-12-01T12:00:00Z', opensAt } } } }];
    submit();
    await settle();
    expect(q('#error').textContent).toBe(`Hàng chờ chưa mở. Mở lúc ${formatDateTime(opensAt, 'vi')}.`);
    expect(q('#to-queue').hidden).toBe(false);
    expect(q<HTMLAnchorElement>('#to-queue').getAttribute('href')).toBe(`/waiting?return=/checkout/dem-nhac&event=${EV}`);
  });
});

describe('checkout: one admission, one order (409 ADMISSION_USED)', () => {
  it('says it plainly and offers "Vào hàng chờ" to buy more', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 409, body: { error: { code: 'ADMISSION_USED', message: 'x', details: {} } } }];
    submit();
    await settle();
    expect(q('#error').textContent).toBe('Lượt vào này đã có một đơn hàng. Xem đơn trong mục Vé của tôi; muốn mua thêm, hãy vào lại hàng chờ.');
    expect(q('#to-queue').hidden).toBe(false);
    expect(q('#to-queue').textContent).toBe('Vào hàng chờ');
    expect(q<HTMLAnchorElement>('#to-queue').getAttribute('href')).toBe(`/waiting?return=/checkout/dem-nhac&event=${EV}`);
  });
});

describe('leaving the checkout gives the place back', () => {
  it('no admission (queue off): no "Rời khỏi trang mua vé", the links just go', async () => {
    await open();
    expect(q('#leave').hidden).toBe(true);
    const ev = clickLink('#to-events');
    expect(ev.defaultPrevented).toBe(false);
    expect(dialog().hidden).toBe(true);
    expect(releases()).toHaveLength(0);
  });

  it('admitted: the site\'s links ask first; "Ở lại" keeps everything', async () => {
    admitted();
    await open();
    expect(q('#leave').hidden).toBe(false);
    expect(q('#leave').textContent).toBe('Rời khỏi trang mua vé');
    for (const sel of ['a.logo', '#nav a[href="/events"]', '#to-events']) {
      const ev = clickLink(sel);
      expect(ev.defaultPrevented, sel).toBe(true);
      expect(dialog().hidden, sel).toBe(false);
      expect(dialog().getAttribute('role')).toBe('dialog');
      expect(q('#leave-ask').textContent).toBe('Rời trang mua vé? Bạn sẽ mất lượt mua và người tiếp theo trong hàng chờ sẽ được vào.');
      expect(q('#leave-stay').textContent).toBe('Ở lại');
      expect(q('#leave-go').textContent).toBe('Rời trang');
      q<HTMLButtonElement>('#leave-stay').click();
      await settle();
      expect(dialog().hidden).toBe(true);
    }
    expect(releases()).toHaveLength(0);
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(ADM);
    expect(document.body.dataset.step).toBe('PICK');
  });

  it('confirm: one release to the admission\'s own queue, the admission is cleared, then the page goes', async () => {
    const token = jwtOf({ qid: EV, sub: 'c' });
    admitted(token);
    await open();
    q<HTMLButtonElement>('#leave').click();
    expect(dialog().hidden).toBe(false);
    q<HTMLButtonElement>('#leave-go').click();
    q<HTMLButtonElement>('#leave-go').click(); // a double click releases once
    await settle();
    expect(releases()).toHaveLength(1);
    expect(releases()[0]!.search).toBe(`?q=${EV}`);
    expect(releases()[0]!.headers.authorization).toBe('Bearer tok');
    expect(sessionStorage.getItem('dt_wr_admission')).toBeNull();
    expect(document.body.dataset.result).toBe('LEFT');
  });

  it('on the order step "Huỷ giữ vé và rời trang": the order is cancelled, then the place goes back and the page goes', async () => {
    admitted();
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-5') }];
    submit();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
    expect(q('#leave').hidden).toBe(false);
    clickLink('a.logo');
    expect(dialog().hidden).toBe(true);
    expect(holdDialog().hidden).toBe(false);
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    const cancelAt = sent.findIndex((x) => x.path === '/v1/me/orders/o-5/cancel');
    const releaseAt = sent.findIndex((x) => x.path === '/wr/v1/release');
    expect(cancelAt).toBeGreaterThan(-1);
    expect(releaseAt).toBeGreaterThan(cancelAt);
    expect(releases()[0]!.search).toBe(`?q=${EV}`); // back to the event's own queue
    expect(sessionStorage.getItem('dt_wr_admission')).toBeNull();
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toBeNull();
    expect(nav.to).toEqual(['http://localhost:8080/events']);
  });

  it('on the order step "Giữ vé, rời trang": nothing is cancelled or released; the order and the admission stay', async () => {
    admitted();
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-6') }];
    submit();
    await settle();
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-keep').click();
    await settle();
    expect(sent.some((x) => x.path.endsWith('/cancel'))).toBe(false);
    expect(releases()).toHaveLength(0);
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(ADM);
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toContain('o-6');
    expect(nav.to).toEqual(['http://localhost:8080/events']);
  });

  it('a failed release does not keep the buyer: the admission is cleared and the page goes', async () => {
    releaseAnswer = 'network';
    admitted();
    await open();
    q<HTMLButtonElement>('#leave').click();
    q<HTMLButtonElement>('#leave-go').click();
    await settle();
    expect(releases()).toHaveLength(1);
    expect(sessionStorage.getItem('dt_wr_admission')).toBeNull();
    expect(document.body.dataset.result).toBe('LEFT');
  });

  it('logout asks too; "Ở lại" does not log out', async () => {
    admitted();
    await open();
    q<HTMLButtonElement>('#logout').click();
    await settle();
    expect(dialog().hidden).toBe(false);
    q<HTMLButtonElement>('#leave-stay').click();
    await settle();
    expect(sent.some((x) => x.path === '/v1/auth/logout')).toBe(false);
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(ADM);
  });

  it('"Huỷ đơn" keeps the admission: the buyer chooses again and orders with the same one', async () => {
    admitted();
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-1') }, { status: 201, body: orderView('o-2') }];
    submit();
    await settle();
    q<HTMLButtonElement>('#cancel').click();
    await settle();
    expect(document.body.dataset.step).toBe('PICK');
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(ADM);
    expect(q('#leave').hidden).toBe(false);
    expect(q('#adm-timer').hidden).toBe(false); // the time to buy shows again
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    submit();
    await settle();
    expect(posts()).toHaveLength(2);
    expect(posts()[1]!.headers['x-admission-token']).toBe(ADM);
    expect(releases()).toHaveLength(0);
  });
});

describe('an admission of another event is not this checkout\'s', () => {
  const OTHER = '9d1e2f3a-4b5c-4d6e-8f70-112233445566';

  it('no timer, no "Rời khỏi trang mua vé", the links just go, it is not sent, and it is kept for its own event', async () => {
    const token = jwtOf({ qid: OTHER, sub: 'c' });
    admitted(token);
    await open();
    expect(q('#adm-timer').hidden).toBe(true);
    expect(q('#leave').hidden).toBe(true);
    const ev = clickLink('#to-events');
    expect(ev.defaultPrevented).toBe(false);
    expect(dialog().hidden).toBe(true);
    // this event is gated: the guard asks for an admission of its own queue
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 403, body: { error: { code: 'ADMISSION_REQUIRED', details: { queueUrl: `/waiting?return=/checkout/dem-nhac&event=${EV}` } } } }];
    submit();
    await settle();
    expect(posts()).toHaveLength(1);
    expect(posts()[0]!.headers['x-admission-token']).toBeUndefined();
    expect(releases()).toHaveLength(0);
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(token);
  });

  it('a guard refusal on this event (ADMISSION_INVALID) leaves the other event\'s admission alone', async () => {
    const token = jwtOf({ qid: OTHER, sub: 'c' });
    admitted(token);
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 403, body: { error: { code: 'ADMISSION_INVALID' } } }];
    submit();
    await settle();
    expect(sessionStorage.getItem('dt_wr_admission')).toContain(token);
  });

  it('only this event\'s own admission is this checkout\'s; main\'s (or a legacy one) is not: main gates no event', async () => {
    for (const [token, mine] of [[jwtOf({ qid: EV }), true], [jwtOf({ qid: 'main' }), false], [jwtOf({ sub: 'legacy' }), false]] as const) {
      for (const id of intervals.splice(0)) clearInterval(id);
      vi.resetModules();
      document.body.outerHTML = bodyHtml;
      admitted(token);
      await open();
      expect(q('#leave').hidden, token).toBe(!mine);
      expect(q('#adm-timer').hidden, token).toBe(!mine);
    }
  });
});

describe('leaving while "Đặt vé" is on its way', () => {
  it('no "Rời khỏi trang mua vé" and no leave dialog until the order answers', async () => {
    admitted();
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = ['hang'];
    submit();
    await settle();
    expect(answerHung).not.toBeNull();
    expect(q('#leave').hidden).toBe(true);
    q<HTMLButtonElement>('#leave').click();
    const ev = clickLink('#to-events');
    expect(ev.defaultPrevented).toBe(true); // the order's answer decides first
    expect(dialog().hidden).toBe(true);
    expect(releases()).toHaveLength(0);
    answerHung!({ status: 201, body: orderView('o-9') });
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
    expect(q('#leave').hidden).toBe(false);
    clickLink('#to-events');
    expect(holdDialog().hidden).toBe(false); // an order holds tickets now: "Huỷ giữ vé?"
  });
});

describe('the checkout reuses the buyer\'s profile (GO-API-68)', () => {
  const PAY_OK = { status: 200, body: { attemptId: 'a', payUrl: '/v1/payments/mock/pay?ref=X', amount: '500000', expiresAt: '2026-12-01T00:00:00Z' } };
  const patches = () => sent.filter((x) => x.method === 'PATCH' && x.path === '/v1/me');
  async function toOrder(buyerEmail: string | null = null): Promise<void> {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: { ...orderView('o-p'), buyerEmail } }];
    submit();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
  }
  const typeEmail = (v: string) => { const i = q<HTMLInputElement>('#buyer-email'); i.value = v; i.dispatchEvent(new Event('input')); };
  const pay = async () => { q<HTMLButtonElement>('#pay').click(); await settle(); };

  it('the buyer card: name, username, masked phone and the e-mail that gets the tickets; the e-mail row follows the input', async () => {
    me = { fullName: 'Nguyễn A', username: 'nguyen.a', phone: '+84901234567', email: 'acct@example.com' };
    await toOrder();
    const dts = [...document.querySelectorAll('#buyer dt')].map((x) => x.textContent);
    const dds = [...document.querySelectorAll('#buyer dd')].map((x) => x.textContent);
    expect(dts).toEqual(['Họ và tên', 'Tên đăng nhập', 'Số điện thoại', 'Email nhận vé']);
    expect(dds).toEqual(['Nguyễn A', 'nguyen.a', '•••• 4567', 'acct@example.com']);
    expect(q('#buyer-sec').hidden).toBe(false);
    typeEmail(' other@example.com ');
    expect(q('#buyer-email-shown').textContent).toBe('other@example.com');
    expect(q<HTMLAnchorElement>('#edit-profile').getAttribute('href')).toBe('/account?next=%2Fcheckout%2Fdem-nhac');
    expect(q('#edit-profile').textContent).toBe('Sửa thông tin');
  });

  it('no username: no such row; the e-mail is prefilled from the profile, the order\'s own e-mail wins', async () => {
    me = { fullName: 'A', phone: null, email: 'acct@example.com' };
    await toOrder();
    expect([...document.querySelectorAll('#buyer dt')].map((x) => x.textContent)).toEqual(['Họ và tên', 'Email nhận vé']);
    expect(q<HTMLInputElement>('#buyer-email').value).toBe('acct@example.com');
  });

  it('"Sửa thông tin" goes through the leave guard when the tab holds a place', async () => {
    admitted();
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView('o-p') }];
    submit();
    await settle();
    const ev = clickLink('#edit-profile');
    expect(ev.defaultPrevented).toBe(true);
    expect(holdDialog().hidden).toBe(false);
    q<HTMLButtonElement>('#hold-stay').click();
    await settle();
    expect(holdDialog().hidden).toBe(true);
  });

  it('a profile without an e-mail: the typed one is PATCHed after the 2xx pay request, then the redirect', async () => {
    me = { fullName: 'A', phone: '0901234567', email: null };
    await toOrder();
    typeEmail('new@example.com');
    payAnswers = [PAY_OK];
    await pay();
    expect(patches()).toHaveLength(1);
    expect(patches()[0]!.body).toEqual({ emailIfUnset: 'new@example.com' });
    expect(patches()[0]!.headers.authorization).toBe('Bearer tok');
    const order = sent.map((x) => x.method + ' ' + x.path);
    expect(order.indexOf('PATCH /v1/me')).toBeGreaterThan(order.findIndex((x) => x.endsWith('/payments')));
    expect(nav.to).toEqual(['http://localhost:8080/v1/payments/mock/pay?ref=X']);
  });

  it('a profile that has an e-mail is never overwritten, even by a different typed one', async () => {
    me = { fullName: 'A', phone: null, email: 'acct@example.com' };
    await toOrder();
    typeEmail('different@example.com');
    payAnswers = [PAY_OK];
    await pay();
    expect(patches()).toHaveLength(0);
    expect(nav.to).toHaveLength(1);
  });

  it('no PATCH when the pay request fails (4xx / 5xx); a retry that succeeds then saves it', async () => {
    me = { fullName: 'A', phone: null, email: null };
    await toOrder();
    typeEmail('new@example.com');
    payAnswers = [{ status: 422, body: { error: { code: 'VALIDATION_FAILED' } } }, { status: 502, body: { error: { code: 'PAYMENT_PROVIDER_UNAVAILABLE' } } }, PAY_OK];
    await pay();
    await pay();
    expect(patches()).toHaveLength(0);
    expect(nav.to).toEqual([]);
    await pay();
    expect(patches()).toHaveLength(1);
  });

  it('after a saved e-mail a second pay on the same page does not PATCH again', async () => {
    me = { fullName: 'A', phone: null, email: null };
    await toOrder();
    typeEmail('new@example.com');
    payAnswers = [{ status: 502, body: { error: { code: 'PAYMENT_PROVIDER_UNAVAILABLE' } } }, PAY_OK, PAY_OK];
    await pay();
    await pay();
    expect(patches()).toHaveLength(1);
    await pay();
    expect(patches()).toHaveLength(1);
  });

  it('a failed PATCH never blocks the redirect', async () => {
    me = { fullName: 'A', phone: null, email: null };
    for (const a of [{ status: 500, body: { error: { code: 'INTERNAL' } } }, 'network'] as Answer[]) {
      nav.to = [];
      patchAnswer = a;
      document.body.outerHTML = bodyHtml;
      sessionStorage.clear();
      sessionStorage.setItem('dt_access', 'tok');
      vi.resetModules();
      await toOrder();
      typeEmail('new@example.com');
      payAnswers = [PAY_OK];
      await pay();
      expect(nav.to).toEqual(['http://localhost:8080/v1/payments/mock/pay?ref=X']);
    }
  });

  it('a PATCH that never answers holds the redirect for at most one second, sent with keepalive', async () => {
    me = { fullName: 'A', phone: null, email: null };
    patchAnswer = 'hang';
    await toOrder();
    typeEmail('new@example.com');
    payAnswers = [PAY_OK];
    const t0 = Date.now();
    await pay();
    expect(patches()).toHaveLength(1);
    expect(nav.to).toEqual([]); // still waiting
    await vi.waitFor(() => expect(nav.to).toEqual(['http://localhost:8080/v1/payments/mock/pay?ref=X']), { timeout: 1500, interval: 50 });
    expect(Date.now() - t0).toBeLessThanOrEqual(1300);
    const call = (fetch as unknown as { mock: { calls: [string, RequestInit][] } }).mock.calls.find(([u, i]) => u === '/v1/me' && i.method === 'PATCH')!;
    expect(call[1].keepalive).toBe(true);
  });
});

describe('"Huỷ giữ vé?": leaving while the order holds tickets (GO-API-143)', () => {
  const cancels = () => sent.filter((x) => x.method === 'POST' && x.path.endsWith('/cancel'));
  /** Would the browser ask before unloading? */
  function unloadAsks(): boolean {
    const ev = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(ev);
    return ev.defaultPrevented;
  }
  async function toOrder(id = 'o-h'): Promise<void> {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: orderView(id) }];
    submit();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
  }
  const back = () => window.dispatchEvent(new PopStateEvent('popstate', { state: null }));

  it('no order: no question, no browser prompt, the links just go', async () => {
    await open();
    expect(unloadAsks()).toBe(false);
    expect(clickLink('#to-events').defaultPrevented).toBe(false);
    expect(holdDialog().hidden).toBe(true);
  });

  it('an order awaiting payment: the links ask "Huỷ giữ vé?" with the time left; the browser prompt is set', async () => {
    const push = vi.spyOn(history, 'pushState');
    await toOrder();
    expect(unloadAsks()).toBe(true);
    expect(push).toHaveBeenCalledTimes(1); // the guard entry for Back
    expect(history.state).toMatchObject({ dtHold: true });
    expect(q('#leave').hidden).toBe(false); // the page's own way off, also without a queue
    for (const sel of ['a.logo', '#to-events', '#leave']) {
      const ev = clickLink(sel);
      if (sel !== '#leave') expect(ev.defaultPrevented, sel).toBe(true); // a link: held back
      expect(holdDialog().hidden, sel).toBe(false);
      expect(holdDialog().getAttribute('role')).toBe('dialog');
      expect(holdDialog().getAttribute('aria-modal')).toBe('true');
      expect(q('#hold-title').textContent).toBe('Huỷ giữ vé?');
      expect(q('#hold-ask').textContent).toMatch(/^Vé bạn đang giữ sẽ được trả lại ngay để người khác mua\. Vé còn được giữ cho bạn (09:5\d|10:00)\.$/);
      expect(q('#hold-release').textContent).toBe('Huỷ giữ vé và rời trang');
      expect(q('#hold-keep').textContent).toBe('Giữ vé, rời trang');
      expect(q('#hold-stay').textContent).toBe('Ở lại');
      expect(document.activeElement).toBe(q('#hold-stay'));
      q<HTMLButtonElement>('#hold-stay').click();
      expect(holdDialog().hidden).toBe(true);
    }
    expect(cancels()).toHaveLength(0);
    expect(nav.to).toEqual([]);
  });

  it('Escape is "Ở lại"; Tab stays inside the dialog', async () => {
    await toOrder();
    clickLink('#to-events');
    const key = (k: string, shift = false) => {
      const ev = new KeyboardEvent('keydown', { key: k, shiftKey: shift, bubbles: true, cancelable: true });
      document.activeElement!.dispatchEvent(ev);
      return ev;
    };
    q<HTMLButtonElement>('#hold-stay').focus();
    expect(key('Tab').defaultPrevented).toBe(true); // the last button wraps to the first
    expect(document.activeElement).toBe(q('#hold-release'));
    expect(key('Tab', true).defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(q('#hold-stay'));
    key('Escape');
    expect(holdDialog().hidden).toBe(true);
    expect(cancels()).toHaveLength(0);
    expect(nav.to).toEqual([]);
  });

  it('"Huỷ giữ vé và rời trang": one cancel with an Idempotency-Key (a double click too), then the page goes', async () => {
    await toOrder('o-r');
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-release').click();
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    expect(cancels()).toHaveLength(1);
    expect(cancels()[0]!.path).toBe('/v1/me/orders/o-r/cancel');
    expect(cancels()[0]!.headers['idempotency-key']).toMatch(/.{16,}/);
    expect(releases()).toHaveLength(0); // no admission: nothing to give back to a queue
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toBeNull();
    expect(document.body.dataset.result).toBe('CANCELLED');
    expect(nav.to).toEqual(['http://localhost:8080/events']);
    expect(unloadAsks()).toBe(false); // on the way out: no browser prompt on top
  });

  it('a cancel that fails stays: the dialog closes, the error shows, the hold and the prompt stay', async () => {
    await toOrder('o-f');
    const fetchMock = globalThis.fetch as ReturnType<typeof vi.fn>;
    const inner = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (url: string, init: RequestInit) => {
      if (String(url).endsWith('/cancel')) {
        sent.push({ method: 'POST', path: new URL(url, 'http://localhost:8080').pathname, search: '', headers: init.headers as Record<string, string>, body: undefined });
        return json({ status: 422, body: { error: { code: 'VALIDATION_FAILED', message: 'x' } } });
      }
      return inner(url, init);
    });
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    expect(cancels()).toHaveLength(1);
    expect(holdDialog().hidden).toBe(true);
    expect(q('#error').hidden).toBe(false);
    expect(q('#error').textContent).not.toBe('');
    expect(nav.to).toEqual([]);
    expect(document.body.dataset.step).toBe('ORDER');
    expect(q<HTMLButtonElement>('#pay').disabled).toBe(false);
    expect(unloadAsks()).toBe(true);
    clickLink('#to-events'); // and it can be asked again
    expect(holdDialog().hidden).toBe(false);
    expect(q<HTMLButtonElement>('#hold-release').disabled).toBe(false);
  });

  it('the order is already over (ORDER_NOT_PENDING: paid, expired, cancelled): the page just goes', async () => {
    await toOrder('o-x');
    const fetchMock = globalThis.fetch as ReturnType<typeof vi.fn>;
    const inner = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (url: string, init: RequestInit) => {
      if (String(url).endsWith('/cancel')) return json({ status: 409, body: { error: { code: 'ORDER_NOT_PENDING', message: 'x' } } });
      return inner(url, init);
    });
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    expect(nav.to).toEqual(['http://localhost:8080/events']);
    expect(q('#error').hidden).toBe(true);
  });

  it('"Giữ vé, rời trang": no request, the page goes, the order memo stays for a return', async () => {
    await toOrder('o-k');
    clickLink('a.logo');
    q<HTMLButtonElement>('#hold-keep').click();
    await settle();
    expect(cancels()).toHaveLength(0);
    expect(nav.to).toEqual(['http://localhost:8080/events']);
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toContain('o-k');
    expect(unloadAsks()).toBe(false);
  });

  it('the browser\'s Back asks; "Ở lại" puts the guard entry back; leaving goes back', async () => {
    const backSpy = vi.spyOn(history, 'back').mockImplementation(() => {});
    Object.defineProperty(document, 'referrer', { value: 'http://localhost:8080/events', configurable: true });
    await toOrder('o-b');
    const push = vi.spyOn(history, 'pushState');
    history.replaceState(null, '', location.href); // Back popped the guard entry
    back();
    expect(holdDialog().hidden).toBe(false);
    q<HTMLButtonElement>('#hold-stay').click();
    expect(push).toHaveBeenCalledTimes(1);
    expect(history.state).toMatchObject({ dtHold: true });
    expect(backSpy).not.toHaveBeenCalled();
    history.replaceState(null, '', location.href);
    back();
    q<HTMLButtonElement>('#hold-keep').click();
    await settle();
    expect(backSpy).toHaveBeenCalledTimes(1);
    expect(cancels()).toHaveLength(0);
    expect(unloadAsks()).toBe(false);
  });

  it('Back then "Huỷ giữ vé và rời trang": cancel, then back', async () => {
    const backSpy = vi.spyOn(history, 'back').mockImplementation(() => {});
    Object.defineProperty(document, 'referrer', { value: 'http://localhost:8080/events', configurable: true });
    await toOrder('o-bb');
    history.replaceState(null, '', location.href);
    back();
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    expect(cancels()).toHaveLength(1);
    expect(backSpy).toHaveBeenCalledTimes(1);
  });

  it('"Huỷ đơn" ends the hold: no prompt, and Back passes through the guard entry', async () => {
    const backSpy = vi.spyOn(history, 'back').mockImplementation(() => {});
    Object.defineProperty(document, 'referrer', { value: 'http://localhost:8080/events', configurable: true });
    await toOrder('o-c');
    q<HTMLButtonElement>('#cancel').click();
    await settle();
    expect(document.body.dataset.step).toBe('PICK');
    expect(unloadAsks()).toBe(false);
    history.replaceState(null, '', location.href);
    back();
    expect(holdDialog().hidden).toBe(true);
    expect(backSpy).toHaveBeenCalledTimes(1);
  });

  it('on the way to the gateway: no question, no prompt', async () => {
    await toOrder('o-g');
    payAnswers = [{ status: 200, body: { attemptId: 'a', payUrl: '/v1/payments/mock/pay?ref=X' } }];
    q<HTMLButtonElement>('#pay').click();
    await settle();
    expect(nav.to).toHaveLength(1);
    expect(nav.to[0]).toContain('/v1/payments/mock/pay?ref=X');
    expect(unloadAsks()).toBe(false);
    back();
    expect(holdDialog().hidden).toBe(true);
  });

  it('a paid order (back from the gateway) goes to its result without a prompt', async () => {
    sessionStorage.setItem('dt_order:dem-nhac', JSON.stringify({ orderId: 'o-paid', status: 'PENDING_PAYMENT' }));
    orderGet = (id) => ({ ...orderView(id), status: 'PAID' });
    await import('../src/checkout.js');
    await settle();
    expect(nav.to).toEqual(['/payment-result?orderId=o-paid']);
    expect(unloadAsks()).toBe(false);
  });

  const restore = () => {
    const ev = new Event('pageshow');
    Object.defineProperty(ev, 'persisted', { value: true });
    window.dispatchEvent(ev);
  };

  it('restored from the bfcache after "Giữ vé, rời trang": the order is read again, the guard and "Thanh toán" are back', async () => {
    await toOrder('o-bf');
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-keep').click();
    await settle();
    expect(unloadAsks()).toBe(false);
    const before = sent.length;
    restore();
    await settle();
    expect(sent.slice(before).some((x) => x.method === 'GET' && x.path === '/v1/me/orders/o-bf')).toBe(true);
    expect(document.body.dataset.step).toBe('ORDER');
    expect(unloadAsks()).toBe(true);
    expect(q<HTMLButtonElement>('#pay').disabled).toBe(false);
    expect(clickLink('#to-events').defaultPrevented).toBe(true);
    expect(holdDialog().hidden).toBe(false);
  });

  it('restored after the gateway redirect: the order still awaits payment, so it shows again with the guard', async () => {
    await toOrder('o-gw');
    payAnswers = [{ status: 200, body: { attemptId: 'a', payUrl: '/v1/payments/mock/pay?ref=X' } }];
    q<HTMLButtonElement>('#pay').click();
    await settle();
    expect(unloadAsks()).toBe(false);
    restore();
    await settle();
    expect(unloadAsks()).toBe(true);
    expect(q<HTMLButtonElement>('#pay').disabled).toBe(false);
  });

  it('restored after "Huỷ giữ vé và rời trang": the order is over, back to choosing; a restore without a departure does nothing', async () => {
    await toOrder('o-rc');
    orderGet = (id) => ({ ...orderView(id), status: 'CANCELLED' });
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    restore();
    await settle();
    expect(document.body.dataset.step).toBe('PICK');
    expect(unloadAsks()).toBe(false);
    const before = sent.length;
    restore();
    await settle();
    expect(sent.length).toBe(before);
  });

  /** Leaves with "Giữ vé, rời trang", then the next GET of the order answers `a` and the page is restored. */
  async function keepThenRestore(id: string, a: () => Promise<Response>): Promise<void> {
    await toOrder(id);
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-keep').click();
    await settle();
    nav.to = [];
    const fetchMock = globalThis.fetch as ReturnType<typeof vi.fn>;
    const inner = fetchMock.getMockImplementation()!;
    let once = true;
    fetchMock.mockImplementation(async (url: string, init: RequestInit) => {
      if (once && String(url).includes(`/v1/me/orders/${id}`) && (init.method ?? 'GET') === 'GET') { once = false; return a(); }
      if (String(url).includes('/v1/auth/refresh')) return json({ status: 401, body: { error: { code: 'UNAUTHENTICATED', message: 'x' } } });
      return inner(url, init);
    });
    restore();
    await settle();
  }

  it('restored, the order cannot be read (network): the order screen and its memo stay, the error shows, "Thử lại" reads again', async () => {
    await keepThenRestore('o-net', async () => { throw new TypeError('Failed to fetch'); });
    expect(document.body.dataset.step).toBe('ORDER');
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toContain('o-net');
    expect(q('#error').hidden).toBe(false);
    expect(q('#retry').hidden).toBe(false);
    expect(unloadAsks()).toBe(true); // still holding: the guard is back
    expect(nav.to).toEqual([]);
    q<HTMLButtonElement>('#retry').click();
    await settle();
    expect(document.body.dataset.step).toBe('ORDER');
    expect(q('#error').hidden).toBe(true);
    expect(q<HTMLButtonElement>('#pay').disabled).toBe(false);
  });

  it('restored, a 5xx: same, nothing is cleared', async () => {
    await keepThenRestore('o-5xx', async () => json({ status: 503, body: { error: { code: 'UNAVAILABLE', message: 'x' } } }));
    expect(document.body.dataset.step).toBe('ORDER');
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toContain('o-5xx');
    expect(q('#error').hidden).toBe(false);
  });

  it('restored, signed out: to the login, the memo stays for the return', async () => {
    await keepThenRestore('o-401', async () => json({ status: 401, body: { error: { code: 'UNAUTHENTICATED', message: 'x' } } }));
    expect(nav.to).toHaveLength(1);
    expect(nav.to[0]).toContain('/login');
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toContain('o-401');
  });

  it('restored, the order expired meanwhile: back to choosing, the memo goes', async () => {
    await keepThenRestore('o-exp', async () => json({ status: 200, body: { ...orderView('o-exp'), status: 'EXPIRED' } }));
    expect(document.body.dataset.step).toBe('PICK');
    expect(sessionStorage.getItem('dt_order:dem-nhac')).toBeNull();
  });

  it('while open, the page behind is inert; "Ở lại" gives the focus back to what opened the dialog', async () => {
    await toOrder('o-in');
    const opener = q<HTMLAnchorElement>('#to-events');
    opener.focus();
    clickLink('#to-events');
    const others = [...holdDialog().parentElement!.children].filter((c) => c !== holdDialog());
    expect(others.length).toBeGreaterThan(0);
    expect(others.every((c) => c.hasAttribute('inert'))).toBe(true);
    expect(holdDialog().hasAttribute('inert')).toBe(false);
    q<HTMLButtonElement>('#hold-stay').click();
    expect(others.some((c) => c.hasAttribute('inert'))).toBe(false);
    expect(document.activeElement).toBe(opener);
  });

  it('while the cancel is on its way the focus stays in the dialog and Escape does nothing', async () => {
    await toOrder('o-fl');
    const fetchMock = globalThis.fetch as ReturnType<typeof vi.fn>;
    const inner = fetchMock.getMockImplementation()!;
    let answer: (() => void) | null = null;
    fetchMock.mockImplementation(async (url: string, init: RequestInit) => {
      if (String(url).endsWith('/cancel')) {
        await new Promise<void>((r) => { answer = r; });
        return json({ status: 200, body: { ...orderView('o-fl'), status: 'CANCELLED' } });
      }
      return inner(url, init);
    });
    clickLink('#to-events');
    q<HTMLButtonElement>('#hold-release').click();
    await settle();
    expect(q<HTMLButtonElement>('#hold-release').disabled).toBe(true);
    expect(holdDialog().contains(document.activeElement)).toBe(true);
    holdDialog().dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(holdDialog().hidden).toBe(false);
    answer!();
    await settle();
    expect(nav.to).toEqual(['http://localhost:8080/events']);
  });

  it('a hold that expired: nothing to give back, no question, no prompt', async () => {
    await open();
    q<HTMLButtonElement>('li[data-tt="ga"] .more').click();
    orderAnswers = [{ status: 201, body: { ...orderView('o-e'), expiresAt: new Date(Date.now() - 1_000).toISOString() } }];
    submit();
    await settle();
    expect(document.body.dataset.result).toBe('EXPIRED');
    expect(unloadAsks()).toBe(false);
    clickLink('#to-events');
    expect(holdDialog().hidden).toBe(true);
  });
});
