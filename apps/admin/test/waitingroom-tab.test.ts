// @vitest-environment jsdom
// The "Phòng chờ" tab: one switch with an in-page confirm (never window.confirm), the settings of a live gate,
// and its live numbers re-read every 3 s while the tab is on screen.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, type AdminApi } from '../src/api.js';
import { waitingRoomTab, type GateLive, type GateState, type QueueHealth, type WrSession } from '../src/waitingroom.js';

const EV = '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f';
const sess = (o: Partial<WrSession> = {}): WrSession => ({
  id: 's1', epoch: 1, state: 'ACTIVE', prequeueAt: '', opensAt: new Date(Date.now() - 60_000).toISOString(), closesAt: null,
  rate: 70, maxActive: 50, burst: null, holdBudget: 6, admissionTtlS: 900, redeemWindowS: 600, hardPause: false, messageVi: null,
  eventId: EV, ...o,
});
const zero: GateLive = { waiting: 0, activeAdmissions: 0, carried: 0, maxActive: 0 };
const OFF: GateState = { on: false, session: null, live: zero };
const ON = (live: GateLive = zero, s = sess()): GateState => ({ on: true, session: s, live });

function mount(gate: GateState, answer: (m: string, p: string, b?: unknown) => unknown = () => ({})) {
  const calls: string[] = [];
  const bodies: unknown[] = [];
  const msgs: { ok: string[]; err: string[]; reloads: number } = { ok: [], err: [], reloads: 0 };
  const api = { call: async (m: string, p: string, b?: unknown) => { calls.push(`${m} ${p}`); bodies.push(b); return answer(m, p, b); } };
  const confirm = vi.spyOn(window, 'confirm');
  const t = waitingRoomTab(api as unknown as AdminApi, { id: EV }, { gate, error: null }, {
    ok: (m) => msgs.ok.push(m), err: (m) => msgs.err.push(m), reload: () => { msgs.reloads++; },
  });
  document.body.replaceChildren(t.el);
  stops.push(t.stop);
  return { calls, bodies, msgs, confirm };
}
const flush = async () => { for (let i = 0; i < 5; i++) await Promise.resolve(); };
const sw = () => document.querySelector<HTMLButtonElement>('[role="switch"]')!;
const warn = () => document.querySelector<HTMLElement>('[data-warn="gate"]');
const posts = (calls: string[]) => calls.filter((c) => !c.startsWith('GET'));
let stops: (() => void)[] = [];
beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { stops.forEach((s) => s()); stops = []; vi.useRealTimers(); vi.restoreAllMocks(); });

describe('the switch', () => {
  it('OFF: "Đang tắt"; turning it on asks in the page first, then POSTs …/on', async () => {
    const m = mount(OFF);
    expect(sw().textContent).toBe('Phòng chờ: Đang tắt');
    expect(sw().getAttribute('aria-checked')).toBe('false');
    expect(document.querySelector('form[aria-label="Cài đặt phòng chờ"]')).toBeNull();
    sw().click();
    expect(warn()!.textContent).toContain('Bật phòng chờ? Mọi khách mua vé sự kiện này phải xếp hàng.');
    expect(posts(m.calls)).toEqual([]);
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(posts(m.calls)).toEqual([`POST /admin/v1/waiting-room/events/${EV}/on`]);
    expect(m.msgs.ok).toEqual(['Đã bật phòng chờ.']);
    expect(m.msgs.reloads).toBe(1);
    expect(m.confirm).not.toHaveBeenCalled();
  });

  it('"Thôi" changes nothing', async () => {
    const m = mount(OFF);
    sw().click();
    warn()!.querySelector<HTMLButtonElement>('[data-warn-cancel]')!.click();
    await flush();
    expect(warn()).toBeNull();
    expect(posts(m.calls)).toEqual([]);
  });

  it('a draft event: the 409 says why', async () => {
    const m = mount(OFF, () => { throw new ApiError(409, 'EVENT_NOT_SELLABLE', { status: 'DRAFT' }); });
    sw().click();
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(m.msgs.err).toEqual(['Sự kiện phải được xuất bản hoặc đang bán để bật phòng chờ.']);
    expect(sw().disabled).toBe(false);
  });

  it('ON: "Đang bật"; turning it off asks first, then POSTs …/off', async () => {
    const m = mount(ON());
    expect(sw().textContent).toBe('Phòng chờ: Đang bật');
    expect(sw().getAttribute('aria-checked')).toBe('true');
    sw().click();
    expect(warn()!.textContent).toContain('Tắt phòng chờ? Khách vào thẳng trang mua vé; người đang xếp hàng được vào mua ngay.');
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(posts(m.calls)).toEqual([`POST /admin/v1/waiting-room/events/${EV}/off`]);
    expect(m.msgs.ok).toEqual(['Đã tắt phòng chờ.']);
  });
});

describe('a live gate', () => {
  it('shows the numbers and re-reads them every 3 s', async () => {
    let live: GateLive = { waiting: 7, activeAdmissions: 20, carried: 3, maxActive: 50 };
    const m = mount(ON(live), () => ON(live));
    const text = (k: string) => document.querySelector(`[data-live="${k}"]`)!.textContent;
    expect(text('waiting')).toContain('Đang chờ: 7');
    expect(text('buying')).toContain('Đang mua: 23 / 50');
    expect(text('split')).toBe('qua phòng chờ: 20 · vào trước khi bật: 3');
    live = { waiting: 2, activeAdmissions: 25, carried: 1, maxActive: 50 };
    await vi.advanceTimersByTimeAsync(3_000);
    expect(m.calls.filter((c) => c.startsWith('GET'))).toEqual([`GET /admin/v1/waiting-room/events/${EV}`]);
    expect(text('waiting')).toContain('Đang chờ: 2');
    expect(text('buying')).toContain('Đang mua: 26 / 50');
  });

  it('no poll while the browser tab is hidden', async () => {
    const m = mount(ON(), () => ON());
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    await vi.advanceTimersByTimeAsync(9_000);
    expect(m.calls).toEqual([]);
  });

  it('saves the changed settings with the session PATCH', async () => {
    const m = mount(ON());
    const form = document.querySelector<HTMLFormElement>('form[aria-label="Cài đặt phòng chờ"]')!;
    const input = (n: string) => form.querySelector<HTMLInputElement>(`[name="${n}"]`)!;
    expect(input('maxActive').value).toBe('50');
    expect(input('ttlMin').value).toBe('15');
    input('maxActive').value = '80';
    input('ttlMin').value = '10';
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await flush();
    expect(posts(m.calls)).toEqual(['PATCH /admin/v1/waiting-room/sessions/s1']);
    expect(m.bodies.at(-1)).toEqual({ maxActive: 80, admissionTtlS: 600 });
    expect(m.msgs.ok).toEqual(['Đã lưu cài đặt phòng chờ.']);
  });

  it('a big rate change asks in the page, then resends with confirm', async () => {
    const m = mount(ON(), (_m, _p, b) => {
      if (!(b as { confirm?: boolean }).confirm) throw new ApiError(409, 'CONFLICT', { reason: 'RATE_CHANGE_NEEDS_CONFIRM', from: 70, to: 500 });
      return sess();
    });
    const form = document.querySelector<HTMLFormElement>('form[aria-label="Cài đặt phòng chờ"]')!;
    form.querySelector<HTMLInputElement>('[name="rate"]')!.value = '500';
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await flush();
    const ask = document.querySelector<HTMLElement>('[data-warn="rate-confirm"]')!;
    expect(ask.textContent).toContain('từ 70 lên 500');
    ask.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(m.bodies.at(-1)).toEqual({ rate: 500, confirm: true });
    expect(m.confirm).not.toHaveBeenCalled();
  });

  it('a gate that opens later says when; ticket types on sale before it warn (GO-API-58)', () => {
    const opensAt = new Date(Date.now() + 3_600_000).toISOString();
    const t = waitingRoomTab({ call: async () => ({}) } as unknown as AdminApi, {
      id: EV, shows: [{ ticketTypes: [{ name: 'VIP', saleStartsAt: new Date(Date.now() - 60_000).toISOString() },
        { name: 'Vé thường', saleStartsAt: opensAt }] }],
    }, { gate: ON(zero, sess({ state: 'SCHEDULED', opensAt })), error: null }, { ok: () => {}, err: () => {}, reload: () => {} });
    stops.push(t.stop);
    document.body.replaceChildren(t.el);
    expect(document.querySelector('[data-gate-line]')!.textContent).toContain('bắt đầu gọi vào mua lúc');
    expect(document.querySelector('[data-warn="early-sale"]')!.textContent)
      .toBe('Vé loại VIP mở bán trước giờ mở hàng chờ — khách chỉ mua được sau khi hàng chờ mở.');
  });
});

describe('the queue status line (GO-API-136)', () => {
  const health = (o: Partial<QueueHealth> = {}): QueueHealth => ({ pg: 'ok', redis: 'ok', writerLagMs: 0, hardPause: null, autoResume: null, ...o });
  const autoPaused = health({ hardPause: { on: true, auto: true, reason: 'PG_UNWRITABLE', since: null },
    autoResume: { healthySince: '2026-12-06T03:00:00.000Z', resumesAt: '2026-12-06T03:01:00.000Z' } });
  const line = () => document.querySelector<HTMLElement>('[data-wr-status]')!;
  const resumeBtn = () => document.querySelector<HTMLButtonElement>('[data-wr-resume]');

  it('calling: a green line, no resume button; the 3 s poll redraws it', async () => {
    let g: GateState = { ...ON(), health: health() };
    mount(g, () => g);
    expect(line().dataset.wrStatus).toBe('ok');
    expect(line().textContent).toBe('Hàng chờ: Đang gọi số');
    expect(resumeBtn()).toBeNull();
    g = { ...ON(), health: autoPaused };
    await vi.advanceTimersByTimeAsync(3_000);
    expect(line().dataset.wrStatus).toBe('warn');
    expect(line().textContent).toContain('Tạm dừng — chờ Postgres ổn định, tự tiếp tục lúc 10:01:00');
    expect(resumeBtn()!.textContent).toBe('Tiếp tục gọi số');
  });

  it('"Tiếp tục gọi số" posts the resume action; 409 CAUSE_PERSISTS asks in the page, then forces', async () => {
    const m = mount({ ...ON(), health: autoPaused }, (_m, p, b) => {
      if (p.endsWith('/actions/resume') && !(b as { force?: boolean }).force) {
        throw new ApiError(409, 'CONFLICT', { reason: 'CAUSE_PERSISTS', writerLagMs: 45_000, limitMs: 30_000 });
      }
      return sess();
    });
    resumeBtn()!.click();
    await flush();
    expect(posts(m.calls)).toEqual(['POST /admin/v1/waiting-room/sessions/s1/actions/resume']);
    expect(m.bodies.at(-1)).toEqual({});
    const ask = document.querySelector<HTMLElement>('[data-warn="wr-resume"]')!;
    expect(ask.textContent).toContain('vẫn chậm 45 giây');
    ask.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(m.bodies.at(-1)).toEqual({ force: true });
    expect(m.msgs.ok).toEqual(['Hàng chờ tiếp tục gọi số.']);
    expect(m.msgs.reloads).toBe(1);
    expect(m.confirm).not.toHaveBeenCalled();
  });

  it('a manual pause says so; Postgres down is red', () => {
    mount({ ...ON(zero, sess({ state: 'PAUSED', hardPause: true })),
      health: health({ hardPause: { on: true, auto: false, reason: 'MANUAL', since: null } }) });
    expect(line().textContent).toBe('Tạm dừng thủ côngTiếp tục gọi số');
    stops.forEach((s) => s()); stops = [];
    mount({ ...ON(), health: health({ pg: 'down' }) });
    expect(line().dataset.wrStatus).toBe('err');
    expect(line().textContent).toBe('Mất kết nối Postgres');
  });
});

describe('fix round 1', () => {
  it('a slow GET is never overlapped: the next round starts 3 s after its answer', async () => {
    let inFlight = 0;
    let maxInFlight = 0;
    let n = 0;
    const m = mount(ON(), async () => {
      inFlight++;
      maxInFlight = Math.max(maxInFlight, inFlight);
      const k = ++n;
      await new Promise((r) => setTimeout(r, 10_000)); // slower than the 3 s period
      inFlight--;
      return ON({ waiting: k, activeAdmissions: 0, carried: 0, maxActive: 50 });
    });
    await vi.advanceTimersByTimeAsync(3_000); // round 1 starts
    await vi.advanceTimersByTimeAsync(9_000); // still waiting: no second GET yet
    expect(m.calls.filter((c) => c.startsWith('GET'))).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1_000); // answer 1 lands
    expect(document.querySelector('[data-live="waiting"]')!.textContent).toContain('Đang chờ: 1');
    await vi.advanceTimersByTimeAsync(3_000 + 10_000);
    expect(document.querySelector('[data-live="waiting"]')!.textContent).toContain('Đang chờ: 2');
    expect(maxInFlight).toBe(1);
  });

  it('Redis unreadable: the switch is there, the numbers say they cannot be read; OFF still posts', async () => {
    const m = mount(ON({ ...zero, unavailable: true }));
    expect(sw().getAttribute('aria-checked')).toBe('true');
    expect(document.querySelector('[data-live="unavailable"]')!.textContent).toBe('Không đọc được số liệu trực tiếp.');
    expect(document.querySelector('[data-live="buying"]')).toBeNull();
    sw().click();
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(posts(m.calls)).toEqual([`POST /admin/v1/waiting-room/events/${EV}/off`]);
  });

  it('a tab that never reaches the page stops polling after a few rounds', async () => {
    const calls: string[] = [];
    const t = waitingRoomTab({ call: async (mm: string, p: string) => { calls.push(`${mm} ${p}`); return ON(); } } as unknown as AdminApi,
      { id: EV }, { gate: ON(), error: null }, { ok: () => {}, err: () => {}, reload: () => {} });
    stops.push(t.stop);
    await vi.advanceTimersByTimeAsync(3_000 * 3);
    expect(vi.getTimerCount()).toBe(0);
    document.body.replaceChildren(t.el); // too late: nothing polls any more
    await vi.advanceTimersByTimeAsync(9_000);
    expect(calls).toEqual([]);
  });

  it('GATE_SWITCHING: the page reloads instead of offering the stale switch again', async () => {
    const m = mount(OFF, () => { throw new ApiError(409, 'CONFLICT', { reason: 'GATE_SWITCHING' }); });
    sw().click();
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(m.msgs.reloads).toBe(1);
    expect(sw().disabled).toBe(true);
  });
});
