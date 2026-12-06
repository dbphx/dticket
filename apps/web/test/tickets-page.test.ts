// @vitest-environment-options {"url": "http://localhost:8080/tickets"}
// "Vé của tôi" (src/tickets-page.ts) in jsdom with a fake api: tickets grouped by show (Asia/Ho_Chi_Minh),
// the QR drawn from `qr` in alphanumeric mode (ECC M, quiet zone 4), VOID / CHECKED_IN lines, the two tabs,
// "Phóng to QR", and the offline copy in localStorage (dt_my_tickets_v1) with its "Cập nhật lúc" banner.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import qrcode from 'qrcode-generator';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const nav = vi.hoisted(() => ({ to: [] as string[] }));
vi.mock('../src/go.js', () => ({ go: { replace: (u: string) => { nav.to.push(u); }, assign: (u: string) => { nav.to.push(u); } } }));

const html = readFileSync(resolve(__dirname, '../tickets.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

// a real signed QR text (shared vectors, backend/internal/tickets/qr/testdata/vectors.json)
const vectors = JSON.parse(readFileSync(resolve(__dirname, '../../../backend/internal/tickets/qr/testdata/vectors.json'), 'utf8')) as
  { vectors: { name: string; text: string }[] };
const QR = vectors.vectors.find((v) => v.name === 'ga')!.text;
const QR2 = vectors.vectors.find((v) => v.name !== 'ga' && v.text)!.text;

const UPCOMING = {
  shows: [
    {
      showId: 's1', eventId: 'e1', eventTitle: 'Đêm nhạc Mùa Hạ', showName: 'Suất tối', startsAt: '2026-12-20T12:30:00Z',
      venueName: 'Nhà hát Lớn', venueAddress: 'Hà Nội',
      tickets: [
        { id: 't1', code: '7K3M9QX2TB', status: 'VALID', ticketTypeName: 'Vé thường', qr: QR },
        { id: 't2', code: 'ABCDEFGHJK', status: 'CHECKED_IN', ticketTypeName: 'Ghế VIP', seatLabel: 'A-12-05', qr: QR2, checkedInAt: '2026-12-20T12:05:00Z' },
      ],
    },
    {
      showId: 's2', eventId: 'e2', eventTitle: 'Hoà nhạc Giáng sinh', showName: '', startsAt: '2026-12-24T13:00:00Z',
      venueName: 'Cung Văn hoá', venueAddress: '',
      tickets: [{ id: 't3', code: '0123456789', status: 'VOID', ticketTypeName: 'Khu đứng', zoneCode: 'Z1', voidReason: 'SHOW_CANCELLED' }],
    },
  ],
};
const PAST = {
  shows: [{
    showId: 's0', eventId: 'e0', eventTitle: 'Đêm cũ', showName: '', startsAt: '2026-10-01T12:00:00Z', venueName: 'Nhà hát', venueAddress: '',
    tickets: [{ id: 't0', code: 'PASTPASTPA', status: 'CHECKED_IN', ticketTypeName: 'Vé thường', qr: QR, checkedInAt: '2026-10-01T11:45:00Z' }],
  }],
};

/** An access token shaped like identity's (a JWT; only its `sub` is read by the page). */
const jwt = (sub: string) => `h.${btoa(JSON.stringify({ sub })).replace(/=+$/, '').replace(/\+/g, '-').replace(/\//g, '_')}.s`;
const saved = (owner: string, data: unknown = UPCOMING) => JSON.stringify({ owner, data, savedAt: '2026-12-01T03:04:00Z' });

type Answer = { status: number; body?: unknown } | 'network';
let routes: Record<string, () => Answer> = {};
let sent: string[] = [];

beforeEach(() => {
  vi.resetModules();
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  nav.to = [];
  sent = [];
  sessionStorage.clear();
  localStorage.clear();
  sessionStorage.setItem('dt_access', jwt('c1'));
  document.body.outerHTML = bodyHtml;
  routes = {
    'GET /v1/me/tickets?upcoming=true': () => ({ status: 200, body: UPCOMING }),
    'GET /v1/me/tickets?upcoming=false': () => ({ status: 200, body: PAST }),
    'GET /v1/me': () => ({ status: 200, body: { id: 'c1', profileComplete: true, fullName: 'An' } }),
    'POST /v1/auth/refresh': () => ({ status: 401, body: { error: { code: 'REFRESH_INVALID' } } }),
  };
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const u = new URL(url, 'http://localhost:8080');
    const key = `${init?.method ?? 'GET'} ${u.pathname}${u.search}`;
    sent.push(key);
    const a = routes[key]?.() ?? { status: 404, body: { error: { code: 'NOT_FOUND' } } };
    if (a === 'network') throw new TypeError('Failed to fetch');
    return new Response(a.body === undefined ? null : JSON.stringify(a.body), { status: a.status });
  }));
});
afterEach(() => { vi.unstubAllGlobals(); });

async function open(): Promise<void> {
  await import('../src/tickets-page.js');
  await settle();
}
async function settle(): Promise<void> {
  for (let i = 0; i < 20; i++) await new Promise((r) => setTimeout(r, 0));
}
const q = (s: string) => document.querySelector(s) as HTMLElement;
const qa = (s: string) => [...document.querySelectorAll<HTMLElement>(s)];

/** The path the page must draw for `text`: alphanumeric, ECC M, a 4-module quiet zone. */
function expectedPath(text: string): { d: string; size: number } {
  const c = qrcode(0, 'M');
  c.addData(text, 'Alphanumeric');
  c.make();
  const n = c.getModuleCount();
  let d = '';
  for (let r = 0; r < n; r++) for (let k = 0; k < n; k++) if (c.isDark(r, k)) d += `M${k + 4} ${r + 4}h1v1h-1z`;
  return { d, size: n + 8 };
}

describe('Vé của tôi', () => {
  it('groups the tickets by show, with the show time in Asia/Ho_Chi_Minh', async () => {
    await open();
    expect(document.title).toBe('Vé của tôi — DTicket');
    expect(q('h1').textContent).toBe('Vé của tôi');
    expect(document.body.dataset.state).toBe('READY');
    const shows = qa('#panel-upcoming .show');
    expect(shows).toHaveLength(2);
    expect(shows[0]!.querySelector('h2')!.textContent).toBe('Đêm nhạc Mùa Hạ');
    expect(shows[0]!.querySelector('.when')!.textContent).toContain('CN, 20/12/2026 · 19:30');
    expect(shows[0]!.querySelector('.where')!.textContent).toBe('Nhà hát Lớn, Hà Nội');
    expect(shows[0]!.querySelectorAll('.my-ticket')).toHaveLength(2);
    expect(shows[1]!.querySelector('.when')!.textContent).toContain('20:00');
    expect(q('[data-ticket="t1"] .code').textContent).toBe('7K3M9QX2TB');
    expect(q('[data-ticket="t2"] .seat').textContent).toContain('A-12-05');
    expect(sent).toContain('GET /v1/me/tickets?upcoming=true');
    // the bright-screen hint
    expect(q('#hint').textContent).toBe('Tăng độ sáng màn hình khi quét vé');
  });

  it('draws the QR of `qr` in alphanumeric mode, ECC M, quiet zone 4', async () => {
    await open();
    const svg = q('[data-ticket="t1"] svg.qr');
    expect(svg).not.toBeNull();
    expect(svg.dataset.mode).toBe('alphanumeric');
    expect(svg.dataset.ecc).toBe('M');
    const want = expectedPath(QR);
    expect(svg.getAttribute('viewBox')).toBe(`0 0 ${want.size} ${want.size}`);
    expect(svg.querySelector('path.dark')!.getAttribute('d')).toBe(want.d);
    // a byte-mode QR of the same text would be a different (larger) symbol
    const b = qrcode(0, 'M'); b.addData(QR, 'Byte'); b.make();
    expect(b.getModuleCount() + 8).toBeGreaterThan(want.size);
    expect(q('[data-ticket="t1"]').getAttribute('aria-label') ?? q('[data-ticket="t1"] svg.qr').getAttribute('aria-label')).toBeTruthy();
  });

  it('VOID: "Vé đã huỷ" and no QR; CHECKED_IN: "Đã vào cổng lúc hh:mm" (Vietnam time)', async () => {
    await open();
    const v = q('[data-ticket="t3"]');
    expect(v.dataset.status).toBe('VOID');
    expect(v.querySelector('.status')!.textContent).toBe('Vé đã huỷ');
    expect(v.querySelector('svg')).toBeNull();
    expect(v.querySelector('button.zoom')).toBeNull();
    const c = q('[data-ticket="t2"]');
    expect(c.querySelector('.status')!.textContent).toBe('Đã vào cổng lúc 19:05');
  });

  it('saves the answer for offline use: dt_my_tickets_v1 = {owner (the token sub), data, savedAt}', async () => {
    await open();
    const copy = JSON.parse(localStorage.getItem('dt_my_tickets_v1')!) as { owner: string; data: unknown; savedAt: string };
    expect(copy.owner).toBe('c1');
    expect(copy.data).toEqual(UPCOMING);
    expect(Date.parse(copy.savedAt)).toBeGreaterThan(Date.now() - 60_000);
    expect(q('#offline').hidden).toBe(true);
  });

  it('fetch fails → the saved copy with "Cập nhật lúc hh:mm"', async () => {
    localStorage.setItem('dt_my_tickets_v1', saved('c1'));
    routes['GET /v1/me/tickets?upcoming=true'] = () => 'network';
    await open();
    expect(document.body.dataset.state).toBe('CACHED');
    expect(q('#offline').hidden).toBe(false);
    expect(q('#offline').textContent).toBe('Cập nhật lúc 10:04');
    expect(qa('#panel-upcoming .show')).toHaveLength(2);
    expect(q('[data-ticket="t1"] svg.qr')).not.toBeNull();
  });

  it('offline in a new tab (no token, the refresh cannot reach the api) → the saved copy', async () => {
    sessionStorage.clear();
    localStorage.setItem('dt_my_tickets_v1', saved('c1'));
    routes['POST /v1/auth/refresh'] = () => 'network';
    routes['GET /v1/me/tickets?upcoming=true'] = () => 'network';
    await open();
    expect(nav.to).toEqual([]);
    expect(q('#offline').textContent).toBe('Cập nhật lúc 10:04');
    expect(qa('#panel-upcoming .show')).toHaveLength(2);
  });

  it('another account signed in on this browser: its copy is never shown, it is deleted', async () => {
    localStorage.setItem('dt_my_tickets_v1', saved('c-previous'));
    routes['GET /v1/me/tickets?upcoming=true'] = () => 'network';
    await open();
    expect(document.body.dataset.state).toBe('ERROR');
    expect(qa('.my-ticket')).toHaveLength(0);
    expect(document.querySelector('svg.qr')).toBeNull();
    expect(localStorage.getItem('dt_my_tickets_v1')).toBeNull();
  });

  it('a copy without an owner (older format) is dropped, not shown', async () => {
    localStorage.setItem('dt_my_tickets_v1', JSON.stringify({ data: UPCOMING, savedAt: '2026-12-01T03:04:00Z' }));
    routes['GET /v1/me/tickets?upcoming=true'] = () => ({ status: 503, body: { error: { code: 'SERVICE_UNAVAILABLE' } } });
    await open();
    expect(document.body.dataset.state).toBe('ERROR');
    expect(localStorage.getItem('dt_my_tickets_v1')).toBeNull();
  });

  it('a token without a sub: the answer is shown but not saved', async () => {
    sessionStorage.setItem('dt_access', 'opaque-token');
    localStorage.setItem('dt_my_tickets_v1', saved('c1'));
    await open();
    expect(document.body.dataset.state).toBe('READY');
    expect(localStorage.getItem('dt_my_tickets_v1')).toBeNull();
  });

  it('fetch fails, nothing saved → an error, no crash; storage that throws is not fatal', async () => {
    routes['GET /v1/me/tickets?upcoming=true'] = () => 'network';
    // site data blocked: window.localStorage itself throws
    const desc = Object.getOwnPropertyDescriptor(window, 'localStorage')!;
    Object.defineProperty(window, 'localStorage', { configurable: true, get() { throw new DOMException('blocked', 'SecurityError'); } });
    try {
      await open();
    } finally {
      Object.defineProperty(window, 'localStorage', desc);
    }
    expect(document.body.dataset.state).toBe('ERROR');
    expect(q('#load-error').hidden).toBe(false);
  });

  it('signed out (the refresh says 401) → login, the saved copy is dropped', async () => {
    sessionStorage.clear();
    localStorage.setItem('dt_my_tickets_v1', saved('c1'));
    await open();
    expect(nav.to).toEqual(['/login?next=%2Ftickets']);
    expect(localStorage.getItem('dt_my_tickets_v1')).toBeNull();
  });

  it('no tickets → the empty line', async () => {
    routes['GET /v1/me/tickets?upcoming=true'] = () => ({ status: 200, body: { shows: [] } });
    await open();
    expect(q('#panel-upcoming .empty').textContent).toBe('Bạn chưa có vé cho suất diễn sắp tới.');
  });

  it('tabs "Sắp tới" / "Đã qua": the past tab loads upcoming=false once', async () => {
    await open();
    const tabs = qa('[role="tab"]');
    expect(tabs.map((t) => t.textContent)).toEqual(['Vé sắp tới', 'Đã qua', 'Đơn hàng']);
    expect(q('#panel-past').hidden).toBe(true);
    (q('#tab-past') as HTMLButtonElement).click();
    await settle();
    expect(q('#panel-past').hidden).toBe(false);
    expect(q('#panel-upcoming').hidden).toBe(true);
    expect(qa('#panel-past .show')).toHaveLength(1);
    expect(q('[data-ticket="t0"] .status').textContent).toBe('Đã vào cổng lúc 18:45');
    (q('#tab-upcoming') as HTMLButtonElement).click();
    (q('#tab-past') as HTMLButtonElement).click();
    await settle();
    expect(sent.filter((s) => s === 'GET /v1/me/tickets?upcoming=false')).toHaveLength(1);
  });

  it('"Phóng to QR" opens a full-screen white QR; Escape and "Đóng" close it', async () => {
    await open();
    const btn = q('[data-ticket="t1"] button.zoom');
    expect(btn.textContent).toBe('Phóng to QR');
    btn.click();
    const full = q('#qr-full');
    expect(full.hidden).toBe(false);
    expect(full.getAttribute('role')).toBe('dialog');
    expect(full.querySelector('svg.qr path.dark')!.getAttribute('d')).toBe(expectedPath(QR).d);
    expect(full.querySelector('.code')!.textContent).toBe('7K3M9QX2TB');
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(full.hidden).toBe(true);
    btn.click();
    expect(full.hidden).toBe(false);
    (full.querySelector('button.close') as HTMLButtonElement).click();
    expect(full.hidden).toBe(true);
  });

  it('the account menu links to "Quản lý vé" (current page)', async () => {
    await open();
    const a = q('#tickets-link');
    expect(a.getAttribute('href')).toBe('/me/tickets');
    expect(a.textContent).toBe('Quản lý vé');
    expect(a.getAttribute('role')).toBe('menuitem');
    expect(a.getAttribute('aria-current')).toBe('page');
  });
});
