// @vitest-environment-options {"url": "http://localhost:8080/me/tickets?tab=orders"}
// "Quản lý vé" (/me/tickets, GO-API-144): the tickets page with a third tab "Đơn hàng" (src/orders-panel.ts) in
// jsdom with a fake api: the list newest first, "Xem thêm" pages, the hold countdown, "Huỷ đơn" asked first and
// sent with an Idempotency-Key, "Thanh toán tiếp" back to the checkout, "Xem vé" to that show's tickets,
// "Chi tiết", and errors shown.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const nav = vi.hoisted(() => ({ to: [] as string[] }));
vi.mock('../src/go.js', () => ({ go: { replace: (u: string) => { nav.to.push(u); }, assign: (u: string) => { nav.to.push(u); } } }));

const html = readFileSync(resolve(__dirname, '../tickets.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

const NOW = Date.parse('2026-12-06T10:00:00Z');
const order = (o: Record<string, unknown>) => ({
  orderId: 'o-x', code: 'DT-X', status: 'PAID', eventId: 'e1', eventTitle: 'Đêm nhạc Mùa Hạ', eventSlug: 'dem-nhac-mua-ha',
  showId: 's1', showName: 'Suất tối', startsAt: '2026-12-20T12:30:00Z', venueName: 'Nhà hát Lớn', quantity: 2, total: '1000000',
  refunded: '0', createdAt: '2026-12-06T09:00:00Z', expiresAt: null, paidAt: '2026-12-06T09:05:00Z', ...o,
});
const PENDING = order({ orderId: 'o-1', code: 'DT-PEND', status: 'PENDING_PAYMENT', createdAt: '2026-12-06T09:59:30Z', expiresAt: '2026-12-06T10:09:30Z', paidAt: null });
const PAID = order({ orderId: 'o-2', code: 'DT-PAID', status: 'PAID', showId: 's1' });
const OLD = order({ orderId: 'o-3', code: 'DT-OLD', status: 'CANCELLED', eventTitle: 'Hoà nhạc cũ', createdAt: '2026-11-01T09:00:00Z' });
const UPCOMING = {
  shows: [
    { showId: 's1', eventId: 'e1', eventTitle: 'Đêm nhạc Mùa Hạ', showName: 'Suất tối', startsAt: '2026-12-20T12:30:00Z', venueName: 'Nhà hát Lớn',
      venueAddress: 'Hà Nội', tickets: [{ id: 't1', code: '7K3M9QX2TB', status: 'VALID', ticketTypeName: 'Vé thường', qr: null }] },
    { showId: 's2', eventId: 'e2', eventTitle: 'Hoà nhạc Giáng sinh', showName: '', startsAt: '2026-12-24T13:00:00Z', venueName: 'Cung Văn hoá',
      venueAddress: '', tickets: [{ id: 't3', code: '0123456789', status: 'VALID', ticketTypeName: 'Khu đứng', qr: null }] },
  ],
};

const jwt = (sub: string) => `h.${btoa(JSON.stringify({ sub })).replace(/=+$/, '')}.s`;

type Answer = { status: number; body?: unknown } | 'network';
let routes: Record<string, () => Answer> = {};
let sent: { key: string; idem: string | null }[] = [];

beforeEach(() => {
  vi.resetModules();
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'], now: NOW });
  nav.to = [];
  sent = [];
  sessionStorage.clear();
  localStorage.clear();
  sessionStorage.setItem('dt_access', jwt('c1'));
  history.replaceState(null, '', '/me/tickets?tab=orders');
  document.body.outerHTML = bodyHtml;
  routes = {
    'GET /v1/me/tickets?upcoming=true': () => ({ status: 200, body: UPCOMING }),
    'GET /v1/me/tickets?upcoming=false': () => ({ status: 200, body: { shows: [] } }),
    'GET /v1/me': () => ({ status: 200, body: { id: 'c1', profileComplete: true, fullName: 'Nguyễn Văn An' } }),
    'GET /v1/me/orders?limit=20': () => ({ status: 200, body: { items: [PENDING, PAID], nextCursor: 'c2' } }),
    'GET /v1/me/orders?limit=20&cursor=c2': () => ({ status: 200, body: { items: [OLD], nextCursor: null } }),
    'POST /v1/me/orders/o-1/cancel': () => ({ status: 200, body: { orderId: 'o-1', status: 'CANCELLED' } }),
    'GET /v1/me/orders/o-2': () => ({ status: 200, body: {
      orderId: 'o-2', status: 'PAID', showId: 's1', eventSlug: 'dem-nhac-mua-ha',
      items: [{ ticketTypeId: 'tt', name: 'Vé thường', unitPrice: '500000' }, { ticketTypeId: 'tt2', name: 'VIP', seatLabel: 'A-1', unitPrice: '500000' }],
      pricing: { subtotal: '1000000', paymentFee: '0', discount: '0', total: '1000000' }, expiresAt: null,
      payments: [{ attemptId: 'a1', method: 'VNPAY', status: 'FAILED' }, { attemptId: 'a2', method: 'MOMO', status: 'SUCCEEDED' }],
      refunds: [{ kind: 'CUSTOMER', status: 'PROCESSING' }], buyerEmail: null } }),
    'POST /v1/auth/refresh': () => ({ status: 401, body: { error: { code: 'REFRESH_INVALID' } } }),
  };
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const u = new URL(url, 'http://localhost:8080');
    const key = `${init?.method ?? 'GET'} ${u.pathname}${u.search}`;
    const h = (init?.headers ?? {}) as Record<string, string>;
    sent.push({ key, idem: h['idempotency-key'] ?? null });
    const a = routes[key]?.() ?? { status: 404, body: { error: { code: 'NOT_FOUND' } } };
    if (a === 'network') throw new TypeError('Failed to fetch');
    return new Response(a.body === undefined ? null : JSON.stringify(a.body), { status: a.status });
  }));
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

async function settle(): Promise<void> {
  for (let i = 0; i < 25; i++) await new Promise((r) => setTimeout(r, 0));
}
async function open(): Promise<void> {
  await import('../src/tickets-page.js');
  await settle();
}
const q = <T extends HTMLElement = HTMLElement>(s: string) => document.querySelector(s) as T;
const qa = (s: string) => [...document.querySelectorAll<HTMLElement>(s)];
const row = (id: string) => q(`li.order[data-order="${id}"]`);
const act = (id: string, a: string) => row(id).querySelector<HTMLButtonElement>(`button[data-act="${a}"]`);
const keys = (k: string) => sent.filter((x) => x.key === k);

describe('Quản lý vé: the page', () => {
  it('/me/tickets: "Quản lý vé" with three tabs; ?tab=orders opens "Đơn hàng"', async () => {
    await open();
    expect(document.title).toBe('Quản lý vé — DTicket');
    expect(q('h1').textContent).toBe('Quản lý vé');
    expect(qa('[role="tab"]').map((t) => t.textContent)).toEqual(['Vé sắp tới', 'Đã qua', 'Đơn hàng']);
    expect(q('#tab-orders').getAttribute('aria-selected')).toBe('true');
    expect(q('#panel-orders').hidden).toBe(false);
    expect(q('#panel-upcoming').hidden).toBe(true);
    expect(document.body.dataset.tab).toBe('orders');
    // the upcoming tickets are still fetched (the offline copy at the gate)
    expect(keys('GET /v1/me/tickets?upcoming=true')).toHaveLength(1);
  });

  it('switching tabs keeps the choice in the address (a link back opens the same tab)', async () => {
    await open();
    q('#tab-upcoming').click();
    expect(location.pathname + location.search).toBe('/me/tickets?tab=upcoming');
    q('#tab-orders').click();
    expect(location.search).toBe('?tab=orders');
    expect(keys('GET /v1/me/orders?limit=20')).toHaveLength(1); // loaded once
  });

  it('the account menu: avatar + name opens Quản lý vé, Tài khoản, Đăng xuất', async () => {
    await open();
    const b = q<HTMLButtonElement>('#account');
    expect(b.getAttribute('aria-label')).toBe('Tài khoản: Nguyễn Văn An');
    expect(b.getAttribute('aria-haspopup')).toBe('menu');
    const menu = q(`#${b.getAttribute('aria-controls')!}`);
    expect(menu.hidden).toBe(true);
    b.click();
    expect(menu.hidden).toBe(false);
    expect(b.getAttribute('aria-expanded')).toBe('true');
    expect([...menu.querySelectorAll('[role="menuitem"]')].map((i) => [i.id, i.textContent])).toEqual([
      ['tickets-link', 'Quản lý vé'], ['account-link', 'Tài khoản'], ['logout', 'Đăng xuất'],
    ]);
    expect(document.activeElement?.id).toBe('tickets-link');
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    expect(document.activeElement?.id).toBe('account-link');
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    expect(document.activeElement?.id).toBe('logout');
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(menu.hidden).toBe(true);
    expect(document.activeElement).toBe(b);
  });
});

describe('Đơn hàng: the list', () => {
  it('newest first with event, show, code, quantity, total, time and status', async () => {
    await open();
    const rows = qa('#panel-orders li.order');
    expect(rows.map((r) => r.dataset.order)).toEqual(['o-1', 'o-2']);
    const p = row('o-1');
    expect(p.querySelector('h2')!.textContent).toBe('Đêm nhạc Mùa Hạ');
    expect(p.querySelector('.badge')!.textContent).toBe('Chờ thanh toán');
    expect(p.querySelector('.ord-show')!.textContent).toBe('Suất tối · CN, 20/12/2026 · 19:30 · Nhà hát Lớn');
    expect(p.querySelector('.ord-meta .ord-code')!.textContent).toBe('Mã đơn DT-PEND'); // code and amount: never cut
    expect(p.querySelector('.ord-meta .ord-total')!.textContent).toMatch(/^2 vé · 1\.000\.000\s?₫$/);
    expect(p.querySelector('.ord-when')!.textContent).toBe('Đặt lúc CN, 06/12/2026 · 16:59');
    // the long secondary lines are cut with "…" and keep their full text as the title
    expect(p.querySelector('.ord-show')!.classList.contains('clamp-1')).toBe(true);
    expect(p.querySelector('.ord-show')!.getAttribute('title')).toBe('Suất tối · CN, 20/12/2026 · 19:30 · Nhà hát Lớn');
    expect(row('o-2').querySelector('.badge')!.textContent).toBe('Đã thanh toán');
    expect(act('o-1', 'resume')!.textContent).toBe('Thanh toán tiếp');
    expect(act('o-1', 'cancel')!.textContent).toBe('Huỷ đơn');
    expect(act('o-1', 'tickets')).toBeNull();
    expect(act('o-2', 'tickets')!.textContent).toBe('Xem vé');
    expect(act('o-2', 'cancel')).toBeNull();
  });

  it('"Xem thêm" reads the next page with the cursor and moves the focus to the first new order', async () => {
    await open();
    const more = q<HTMLButtonElement>('#panel-orders button.more');
    expect(more.hidden).toBe(false);
    expect(more.textContent).toBe('Xem thêm');
    more.click();
    await settle();
    expect(keys('GET /v1/me/orders?limit=20&cursor=c2')).toHaveLength(1);
    expect(qa('#panel-orders li.order').map((r) => r.dataset.order)).toEqual(['o-1', 'o-2', 'o-3']);
    expect(row('o-3').querySelector('.badge')!.textContent).toBe('Đã huỷ');
    expect(more.hidden).toBe(true);
    expect(document.activeElement).toBe(row('o-3'));
  });

  it('the hold counts down every second; when it runs out the order shows as expired, without its actions', async () => {
    await open();
    expect(row('o-1').querySelector('.hold')!.textContent).toBe('Giữ vé còn 09:30');
    await vi.advanceTimersByTimeAsync(30_000);
    expect(row('o-1').querySelector('.hold')!.textContent).toBe('Giữ vé còn 09:00');
    const li = row('o-1');
    act('o-1', 'details')!.click(); // an open "Chi tiết" and the focus on "Huỷ đơn" survive the expiry
    act('o-1', 'cancel')!.focus();
    await vi.advanceTimersByTimeAsync(9 * 60_000 + 1_000);
    expect(row('o-1')).toBe(li); // the same element, updated in place
    expect(li.querySelector<HTMLElement>('.order-detail')!.hidden).toBe(false);
    expect(document.activeElement).toBe(act('o-1', 'details'));
    expect(li.querySelector('.hold')).toBeNull();
    expect(row('o-1').dataset.status).toBe('EXPIRED');
    expect(row('o-1').querySelector('.badge')!.textContent).toBe('Hết hạn');
    expect(act('o-1', 'resume')).toBeNull();
    expect(act('o-1', 'cancel')).toBeNull();
    expect(vi.getTimerCount()).toBe(0); // no pending order left: the countdown stopped
  });

  it('an empty list says so', async () => {
    routes['GET /v1/me/orders?limit=20'] = () => ({ status: 200, body: { items: [], nextCursor: null } });
    await open();
    expect(q('#panel-orders .empty').textContent).toBe('Bạn chưa có đơn hàng nào.');
    expect(q<HTMLButtonElement>('#panel-orders button.more').hidden).toBe(true);
  });

  it('a failed load is shown (role=alert) with "Thử lại"', async () => {
    routes['GET /v1/me/orders?limit=20'] = () => 'network';
    await open();
    const err = q('#panel-orders > p.error');
    expect(err.hidden).toBe(false);
    expect(err.getAttribute('role')).toBe('alert');
    expect(err.textContent).toContain('Chưa tải được đơn hàng.');
    routes['GET /v1/me/orders?limit=20'] = () => ({ status: 200, body: { items: [PAID], nextCursor: null } });
    q<HTMLButtonElement>('#panel-orders button[data-act="retry"]').click();
    await settle();
    expect(err.hidden).toBe(true);
    expect(qa('#panel-orders li.order')).toHaveLength(1);
  });

  it('a 401 sends the buyer to the login, back to this page', async () => {
    routes['GET /v1/me/orders?limit=20'] = () => ({ status: 401, body: { error: { code: 'UNAUTHENTICATED' } } });
    await open();
    expect(nav.to).toContain('/login?next=%2Fme%2Ftickets%3Ftab%3Dorders');
  });
});

describe('Đơn hàng: the actions', () => {
  it('"Huỷ đơn" asks first; "Không, giữ đơn" (or Escape) sends nothing', async () => {
    await open();
    act('o-1', 'cancel')!.click();
    await settle();
    const box = q('#cancel-confirm');
    expect(box.hidden).toBe(false);
    expect(box.querySelector('[role="alertdialog"]')!.getAttribute('aria-modal')).toBe('true');
    expect(q('#cc-title').textContent).toBe('Huỷ đơn này?');
    expect(q('#cc-body').textContent).toContain('DT-PEND');
    expect(document.activeElement?.id).toBe('cc-no');
    q('#cc-no').click();
    await settle();
    expect(box.hidden).toBe(true);
    expect(document.activeElement).toBe(act('o-1', 'cancel'));
    act('o-1', 'cancel')!.click();
    await settle();
    box.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await settle();
    expect(box.hidden).toBe(true);
    expect(keys('POST /v1/me/orders/o-1/cancel')).toHaveLength(0);
  });

  it('confirmed: POST …/cancel with an Idempotency-Key; the order shows as cancelled', async () => {
    sessionStorage.setItem('dt_order:dem-nhac-mua-ha', JSON.stringify({ orderId: 'o-1', status: 'PENDING_PAYMENT' }));
    await open();
    act('o-1', 'cancel')!.click();
    await settle();
    q('#cc-yes').click();
    await settle();
    const posts = keys('POST /v1/me/orders/o-1/cancel');
    expect(posts).toHaveLength(1);
    expect(posts[0]!.idem).toMatch(/^[0-9a-f-]{36}$/);
    expect(row('o-1').dataset.status).toBe('CANCELLED');
    expect(row('o-1').querySelector('.badge')!.textContent).toBe('Đã huỷ');
    expect(act('o-1', 'cancel')).toBeNull();
    expect(q('#panel-orders [role="status"]').textContent).toBe('Đã huỷ đơn.');
    expect(sessionStorage.getItem('dt_order:dem-nhac-mua-ha')).toBeNull(); // nothing left to resume
    expect(sessionStorage.getItem('dt_intent:cancel:o-1')).toBeNull();
  });

  it('a cancel leaves the checkout memo of another order of the event alone', async () => {
    sessionStorage.setItem('dt_order:dem-nhac-mua-ha', JSON.stringify({ orderId: 'o-other', status: 'PENDING_PAYMENT' }));
    await open();
    act('o-1', 'cancel')!.click();
    await settle();
    q('#cc-yes').click();
    await settle();
    expect(row('o-1').dataset.status).toBe('CANCELLED');
    expect(JSON.parse(sessionStorage.getItem('dt_order:dem-nhac-mua-ha')!).orderId).toBe('o-other');
  });

  it('a cancel lost to the network shows why and retries with the same key', async () => {
    let n = 0;
    routes['POST /v1/me/orders/o-1/cancel'] = () => (++n === 1 ? 'network' : { status: 200, body: { orderId: 'o-1', status: 'CANCELLED' } });
    await open();
    act('o-1', 'cancel')!.click();
    await settle();
    q('#cc-yes').click();
    await settle();
    const err = row('o-1').querySelector<HTMLElement>('p.error')!;
    expect(err.hidden).toBe(false);
    expect(err.textContent).toBe('Mất kết nối. Kiểm tra mạng rồi thử lại.');
    expect(act('o-1', 'cancel')!.disabled).toBe(false);
    act('o-1', 'cancel')!.click();
    await settle();
    q('#cc-yes').click();
    await settle();
    const posts = keys('POST /v1/me/orders/o-1/cancel');
    expect(posts).toHaveLength(2);
    expect(posts[1]!.idem).toBe(posts[0]!.idem);
    expect(row('o-1').dataset.status).toBe('CANCELLED');
  });

  it('ORDER_NOT_PENDING (paid meanwhile): the order is read again and shown as it is', async () => {
    routes['POST /v1/me/orders/o-1/cancel'] = () => ({ status: 409, body: { error: { code: 'ORDER_NOT_PENDING' } } });
    routes['GET /v1/me/orders/o-1'] = () => ({ status: 200, body: { orderId: 'o-1', status: 'PAID', items: [], pricing: { total: '1' }, payments: [], refunds: [] } });
    await open();
    act('o-1', 'cancel')!.click();
    await settle();
    q('#cc-yes').click();
    await settle();
    expect(row('o-1').dataset.status).toBe('PAID');
    expect(act('o-1', 'tickets')).not.toBeNull();
  });

  it('"Thanh toán tiếp": the checkout of the event, with the order in the tab\'s memo to resume', async () => {
    await open();
    act('o-1', 'resume')!.click();
    expect(JSON.parse(sessionStorage.getItem('dt_order:dem-nhac-mua-ha')!)).toEqual({ orderId: 'o-1', status: 'PENDING_PAYMENT' });
    expect(nav.to).toEqual(['/checkout/dem-nhac-mua-ha']);
  });

  it('"Xem vé": the upcoming tab with that show only; "Xem tất cả vé" shows them all again', async () => {
    await open();
    act('o-2', 'tickets')!.click();
    await settle();
    expect(q('#tab-upcoming').getAttribute('aria-selected')).toBe('true');
    expect(qa('#panel-upcoming .show').map((s) => s.dataset.show)).toEqual(['s1']);
    expect(q('#filter').hidden).toBe(false);
    expect(q('#filter-text').textContent).toBe('Đang xem vé của: Đêm nhạc Mùa Hạ');
    expect(location.search).toBe('?tab=upcoming&show=s1');
    q('#filter-clear').click();
    expect(qa('#panel-upcoming .show').map((s) => s.dataset.show)).toEqual(['s1', 's2']);
    expect(q('#filter').hidden).toBe(true);
    expect(location.search).toBe('?tab=upcoming');
  });

  it('"Xem vé" of a show already played: the past tab, read first, with that show only', async () => {
    const PAST_SHOW = { showId: 's0', eventId: 'e0', eventTitle: 'Đêm cũ', showName: '', startsAt: '2026-10-01T12:00:00Z', venueName: 'Nhà hát',
      venueAddress: '', tickets: [{ id: 't0', code: 'PASTPASTPA', status: 'CHECKED_IN', ticketTypeName: 'Vé thường', qr: null }] };
    routes['GET /v1/me/tickets?upcoming=false'] = () => ({ status: 200, body: { shows: [PAST_SHOW, { ...PAST_SHOW, showId: 's9', eventTitle: 'Khác' }] } });
    routes['GET /v1/me/orders?limit=20'] = () => ({ status: 200, body: { items: [order({ orderId: 'o-9', showId: 's0', eventTitle: 'Đêm cũ' })], nextCursor: null } });
    await open();
    act('o-9', 'tickets')!.click();
    await settle();
    expect(keys('GET /v1/me/tickets?upcoming=false')).toHaveLength(1);
    expect(q('#tab-past').getAttribute('aria-selected')).toBe('true');
    expect(qa('#panel-past .show').map((s) => s.dataset.show)).toEqual(['s0']);
    expect(location.search).toBe('?tab=past&show=s0');
  });

  it('"Xem vé" before the upcoming tickets have answered waits for them', async () => {
    let release!: () => void;
    const gate = new Promise<void>((r) => { release = r; });
    const fetchMock = globalThis.fetch as unknown as ReturnType<typeof vi.fn>;
    const real = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
      if (String(url).includes('/v1/me/tickets?upcoming=true')) await gate;
      return real(url, init);
    });
    await open();
    act('o-2', 'tickets')!.click();
    await settle();
    expect(q('#tab-orders').getAttribute('aria-selected')).toBe('true'); // not yet: the tickets are not known
    release();
    await settle();
    expect(q('#tab-upcoming').getAttribute('aria-selected')).toBe('true');
    expect(qa('#panel-upcoming .show').map((s) => s.dataset.show)).toEqual(['s1']);
    expect(keys('GET /v1/me/tickets?upcoming=false')).toHaveLength(0);
  });

  it('"Chi tiết": items, payment attempts and refunds from GET /v1/me/orders/{id}, once', async () => {
    await open();
    const b = act('o-2', 'details')!;
    expect(b.getAttribute('aria-expanded')).toBe('false');
    b.click();
    await settle();
    expect(b.getAttribute('aria-expanded')).toBe('true');
    expect(b.textContent).toBe('Ẩn chi tiết');
    const box = q(`#${b.getAttribute('aria-controls')!}`);
    expect(box.hidden).toBe(false);
    expect([...box.querySelectorAll('.detail-items li .detail-name')].map((x) => x.textContent)).toEqual(['Vé thường', 'VIP · A-1']);
    expect(box.querySelector('.detail-total')!.textContent).toMatch(/Tổng cộng1\.000\.000/);
    expect([...box.querySelectorAll('.detail-sec')][1]!.textContent).toBe('Thanh toánVNPay · Thất bạiVí MoMo · Thành công'); // method names in words
    expect([...box.querySelectorAll('.detail-sec')][2]!.textContent).toBe('Hoàn tiềnĐang xử lý');
    b.click();
    expect(box.hidden).toBe(true);
    b.click();
    await settle();
    expect(keys('GET /v1/me/orders/o-2')).toHaveLength(1);
  });
});

describe('/tickets (the ticket e-mail\'s link) is the same page', () => {
  it('keeps its title and opens on the upcoming tickets', async () => {
    history.replaceState(null, '', '/tickets');
    await open();
    expect(q('h1').textContent).toBe('Vé của tôi');
    expect(q('#tab-upcoming').getAttribute('aria-selected')).toBe('true');
    expect(keys('GET /v1/me/orders?limit=20')).toHaveLength(0); // the orders only on their tab
  });
});
