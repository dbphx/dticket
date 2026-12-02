// @vitest-environment jsdom
// The "Soát vé" tab: gates, devices (enroll code + QR), live numbers every 5 s, anomalies, CSV downloads.
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { ApiError, type AdminApi } from '../src/api.js';
import { checkinTab, enrollQrSvg, isOnline, ENROLL_PREFIX, STATS_POLL_MS } from '../src/checkin.js';

const SHOW = '11111111-1111-4111-8111-111111111111';
const SHOW2 = '22222222-2222-4222-8222-222222222222';
const TT1 = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const TT2 = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const ev = {
  id: 'ev1',
  shows: [
    { id: SHOW, name: null, startsAt: '2026-12-20T12:00:00Z', status: 'SCHEDULED', ticketTypes: [{ id: TT1, name: 'Vé VIP', zoneCode: 'A' }, { id: TT2, name: 'Vé thường' }],
      sections: [{ code: 'A', name: 'Khu A' }, { code: 'B', name: 'Khu B' }] },
    { id: SHOW2, name: 'Suất phụ', startsAt: '2026-12-21T12:00:00Z', status: 'SCHEDULED', ticketTypes: [], sections: [] },
  ],
};
const G1 = { id: 'g1', showId: SHOW, name: 'Cổng A', allowedTicketTypeIds: [TT1], allowedZoneCodes: ['A'] };
const stats = (o: Record<string, unknown> = {}) => ({
  valid: 100, checkedIn: 40, byGate: [{ gateId: 'g1', name: 'Cổng A', checkedIn: 40, scans: 45 }],
  byTicketType: [{ ticketTypeId: TT1, ticketTypeName: 'Vé VIP', valid: 60, checkedIn: 30 }],
  scansPerMinute15: [], errors: { DUPLICATE: 3 }, devices: [], serverTime: new Date().toISOString(), ...o,
});
const dev = (o: Record<string, unknown> = {}) => ({ id: 'd1', label: 'A-01', showId: SHOW, gateId: 'g1', gateName: 'Cổng A', status: 'ACTIVE',
  lastSeenAt: new Date().toISOString(), batteryLevel: 80, pendingScanCount: 2, ...o });

interface Fx { failGet?: Set<string>; failPost?: Error; gates: any[]; devices: any[]; stats: any; anomalies: any[]; blobs: Record<string, string> }
let fx: Fx;
let calls: string[];
let bodies: Record<string, unknown>;
let stops: (() => void)[] = [];
const flush = async () => { for (let i = 0; i < 8; i++) await Promise.resolve(); };

function mount() {
  const msgs = { ok: [] as string[], err: [] as string[] };
  const saved: { name: string; blob: Blob }[] = [];
  const api = {
    call: async (m: string, p: string, b?: unknown) => {
      calls.push(`${m} ${p}`);
      if (b !== undefined) bodies[`${m} ${p}`] = b;
      if (m === 'GET' && fx.failGet && [...fx.failGet].some((x) => p.endsWith(x))) throw new ApiError(503, 'DOWN');
      if (m === 'POST' && fx.failPost) throw fx.failPost;
      if (m === 'GET' && p.endsWith('/checkin/gates')) return { gates: fx.gates };
      if (m === 'GET' && p.endsWith('/checkin/devices')) return { devices: fx.devices };
      if (m === 'GET' && p.endsWith('/checkin/stats')) return fx.stats;
      if (m === 'GET' && p.endsWith('/checkin/anomalies')) return { anomalies: fx.anomalies };
      if (m === 'POST' && p.endsWith('/checkin/gates')) { const g = { id: 'g2', showId: SHOW, ...(b as object) }; fx.gates.push(g); return g; }
      if (m === 'PATCH' && p.includes('/gates/')) return { ...fx.gates[0], ...(b as object) };
      if (m === 'POST' && p.endsWith('/checkin/devices')) return { deviceId: 'd9', enrollCode: '65490G1J', expiresAt: new Date(Date.now() + 15 * 60_000).toISOString() };
      if (m === 'POST' && p.endsWith('/revoke')) return {};
      return {};
    },
    blob: async (p: string) => { calls.push(`GET ${p}`); return new Blob([fx.blobs[p] ?? '']); },
  };
  const t = checkinTab(api as unknown as AdminApi, ev, { ok: (m) => msgs.ok.push(m), err: (m) => msgs.err.push(m), save: (name, blob) => saved.push({ name, blob }) });
  document.body.replaceChildren(t.el);
  stops.push(t.stop);
  return { t, msgs, saved };
}
const q = <T extends Element = HTMLElement>(s: string) => document.querySelector<T>(s)!;

beforeEach(() => {
  vi_fake();
  fx = { gates: [G1], devices: [dev()], stats: stats(), anomalies: [], blobs: {} };
  calls = []; bodies = {};
});
afterEach(() => { stops.forEach((s) => s()); stops = []; vi_real(); });
import { vi } from 'vitest';
function vi_fake() { vi.useFakeTimers(); }
function vi_real() { vi.useRealTimers(); }

describe('helpers', () => {
  it('the enroll QR content is DTENROLL:{code}', () => {
    expect(ENROLL_PREFIX).toBe('DTENROLL:');
    const svg = enrollQrSvg('65490G1J');
    expect(svg).not.toBeNull();
    expect(svg!.getAttribute('data-qr')).toBe('DTENROLL:65490G1J');
  });
  it('online means seen less than 30 s ago', () => {
    const now = Date.parse('2026-12-02T10:00:00Z');
    expect(isOnline('2026-12-02T09:59:40Z', now)).toBe(true);
    expect(isOnline('2026-12-02T09:59:29Z', now)).toBe(false);
    expect(isOnline(null, now)).toBe(false);
  });
});

describe('the tab', () => {
  it('works per show: the first show loads, switching the selector loads the other', async () => {
    mount(); await flush();
    expect(calls).toContain(`GET /v1/admin/shows/${SHOW}/checkin/gates`);
    const sel = q<HTMLSelectElement>('select[name="show"]');
    expect(sel.options.length).toBe(2);
    sel.value = SHOW2; sel.dispatchEvent(new Event('change'));
    await flush();
    expect(calls).toContain(`GET /v1/admin/shows/${SHOW2}/checkin/gates`);
  });

  it('lists gates and adds one with ticket-type and zone checkboxes', async () => {
    mount(); await flush();
    expect(q('[data-gate="g1"]').textContent).toContain('Cổng A');
    const form = q<HTMLFormElement>('form[aria-label="Thêm cổng"]');
    expect(form.querySelectorAll('input[name="ticketType"]').length).toBe(2);
    expect(form.querySelectorAll('input[name="zone"]').length).toBe(2);
    form.querySelector<HTMLInputElement>('input[name="name"]')!.value = 'Cổng B';
    form.querySelector<HTMLInputElement>(`input[name="ticketType"][value="${TT2}"]`)!.checked = true;
    form.querySelector<HTMLInputElement>('input[name="zone"][value="B"]')!.checked = true;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await flush();
    expect(bodies[`POST /v1/admin/shows/${SHOW}/checkin/gates`]).toEqual({ name: 'Cổng B', allowedTicketTypeIds: [TT2], allowedZoneCodes: ['B'] });
  });

  it('edits a gate (checkboxes prefilled) with PATCH', async () => {
    mount(); await flush();
    q<HTMLButtonElement>('[data-gate="g1"] [data-edit]').click();
    const form = q<HTMLFormElement>('form[aria-label="Sửa cổng Cổng A"]');
    expect(form.querySelector<HTMLInputElement>(`input[name="ticketType"][value="${TT1}"]`)!.checked).toBe(true);
    expect(form.querySelector<HTMLInputElement>(`input[name="ticketType"][value="${TT2}"]`)!.checked).toBe(false);
    form.querySelector<HTMLInputElement>('input[name="zone"][value="B"]')!.checked = true;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await flush();
    expect(bodies[`PATCH /v1/admin/shows/${SHOW}/checkin/gates/g1`]).toEqual({ name: 'Cổng A', allowedTicketTypeIds: [TT1], allowedZoneCodes: ['A', 'B'] });
  });

  it('"Thêm thiết bị" shows the enroll code big, its QR and a 15-minute countdown', async () => {
    mount(); await flush();
    const form = q<HTMLFormElement>('form[aria-label="Thêm thiết bị"]');
    form.querySelector<HTMLInputElement>('input[name="label"]')!.value = 'B-02';
    form.querySelector<HTMLSelectElement>('select[name="gate"]')!.value = 'g1';
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await flush();
    expect(bodies[`POST /v1/admin/shows/${SHOW}/checkin/devices`]).toEqual({ label: 'B-02', gateId: 'g1' });
    const box = q('[data-enroll]');
    expect(box.querySelector('[data-enroll-code]')!.textContent).toBe('65490G1J');
    expect(box.querySelector('svg')!.getAttribute('data-qr')).toBe('DTENROLL:65490G1J');
    expect(box.querySelector('[data-countdown]')!.textContent).toContain('15:00');
    vi.advanceTimersByTime(61_000);
    expect(box.querySelector('[data-countdown]')!.textContent).toContain('13:59');
    vi.advanceTimersByTime(14 * 60_000);
    expect(box.querySelector('[data-countdown]')!.textContent).toContain('hết hạn');
  });

  it('devices table: online dot under 30 s, and revoke asks in the page with the exact text', async () => {
    fx.devices = [dev(), dev({ id: 'd2', label: 'B-01', lastSeenAt: new Date(Date.now() - 120_000).toISOString() })];
    mount(); await flush();
    expect(q('[data-device="d1"] [data-online]').getAttribute('data-online')).toBe('true');
    expect(q('[data-device="d2"] [data-online]').getAttribute('data-online')).toBe('false');
    q<HTMLButtonElement>('[data-device="d1"] [data-revoke]').click();
    expect(q('[data-warn="revoke"]').textContent).toContain('Thu hồi thiết bị A-01? Máy sẽ không quét được nữa.');
    expect(calls.filter((c) => c.endsWith('/revoke'))).toEqual([]);
    q<HTMLButtonElement>('[data-warn-go]').click();
    await flush();
    expect(calls).toContain('POST /v1/admin/checkin/devices/d1/revoke');
    expect(bodies['POST /v1/admin/checkin/devices/d1/revoke']).toEqual({ reason: 'Thu hồi từ trang quản lý' });
  });

  it('no revoke button on a revoked device', async () => {
    fx.devices = [dev({ status: 'REVOKED' })];
    mount(); await flush();
    expect(document.querySelector('[data-device="d1"] [data-revoke]')).toBeNull();
  });

  it('shows the numbers and the anomalies, re-read every 5 s until stop()', async () => {
    fx.anomalies = [{ kind: 'DUPLICATE', scanId: 's1', ticketCode: 'ABC123', gateName: 'Cổng A', deviceLabel: 'A-01', scannedAt: '2026-12-20T13:00:00Z' }];
    const { t } = mount(); await flush();
    expect(q('[data-stats]').textContent).toContain('40');
    expect(q('[data-stats]').textContent).toContain('100');
    expect(q('[data-anomalies]').textContent).toContain('ABC123');
    expect(STATS_POLL_MS).toBe(5000);
    const n = () => calls.filter((c) => c.endsWith('/checkin/stats')).length;
    expect(n()).toBe(1);
    fx.stats = stats({ checkedIn: 77 });
    await vi.advanceTimersByTimeAsync(5000); await flush();
    expect(n()).toBe(2);
    expect(q('[data-stats]').textContent).toContain('77');
    t.stop();
    await vi.advanceTimersByTimeAsync(20_000); await flush();
    expect(n()).toBe(2);
  });

  it('CSV buttons fetch with the staff header path and save via the save hook', async () => {
    fx.blobs[`/v1/admin/shows/${SHOW}/attendees.csv`] = 'ticket_code\n';
    fx.blobs[`/v1/admin/shows/${SHOW}/checkin/scans.csv`] = 'scan_id\n';
    const { saved, msgs } = mount(); await flush();
    const btns = [...document.querySelectorAll('button')];
    btns.find((b) => b.textContent === 'Tải danh sách khách (CSV)')!.click(); await flush();
    btns.find((b) => b.textContent === 'Tải lịch sử quét (CSV)')!.click(); await flush();
    expect(saved.map((s) => s.name)).toEqual([`khach-${SHOW}.csv`, `lich-su-quet-${SHOW}.csv`]);
    expect(await saved[0]!.blob.text()).toBe('ticket_code\n');
    expect(msgs.err).toEqual([]);
  });

  it('an api error is reported in plain words, not thrown', async () => {
    const { msgs } = mount(); await flush();
    const form = q<HTMLFormElement>('form[aria-label="Thêm cổng"]');
    form.querySelector<HTMLInputElement>('input[name="name"]')!.value = 'Cổng A';
    fx.failPost = new ApiError(409, 'GATE_NAME_TAKEN');
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await flush();
    expect(msgs.err).toEqual(['Tên cổng đã có trong suất này.']);
  });

  it('a failing poll says so, keeps rendering what succeeded, and clears on the next success', async () => {
    mount(); await flush();
    expect(q('[data-updated]').getAttribute('data-stale')).toBe('false');
    expect(q('[data-updated]').textContent).toContain('Cập nhật lúc');
    fx.failGet = new Set(['/checkin/stats']);
    fx.anomalies = [{ kind: 'VOID', scanId: 's7', ticketCode: 'ZZZ999', scannedAt: '2026-12-20T13:00:00Z' }];
    await vi.advanceTimersByTimeAsync(5000); await flush();
    expect(q('[data-updated]').getAttribute('data-stale')).toBe('true');
    expect(q('[data-updated]').textContent).toMatch(/Không tải được số liệu lúc \d{2}:\d{2}:\d{2}, đang thử lại/);
    expect(q('[data-anomalies]').textContent).toContain('ZZZ999'); // the other endpoints still render
    expect(q('[data-stats]').textContent).toContain('40'); // old numbers stay, flagged stale
    fx.failGet = undefined;
    await vi.advanceTimersByTimeAsync(5000); await flush();
    expect(q('[data-updated]').getAttribute('data-stale')).toBe('false');
  });
});
