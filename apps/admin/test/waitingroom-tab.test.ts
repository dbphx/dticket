// @vitest-environment jsdom
// The "Phòng chờ" tab: while the main queue has a live session, creating or opening this event's own session
// asks first in the page (buyers of this event admitted through main will have to queue again).
import { afterEach, describe, expect, it } from 'vitest';
import type { AdminApi } from '../src/api.js';
import { waitingRoomTab, type WrSession, type WrViewData } from '../src/waitingroom.js';

const EV = '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f';
const sess = (o: Partial<WrSession>): WrSession => ({
  id: 's', epoch: 1, state: 'ENDED', prequeueAt: '', opensAt: '', closesAt: null, rate: 70, maxActive: null, burst: null,
  holdBudget: 6, admissionTtlS: 900, redeemWindowS: 600, hardPause: false, messageVi: null, eventId: null, ...o,
});

function mount(data: WrViewData) {
  const calls: string[] = [];
  const confirms: string[] = [];
  const api = { call: async (m: string, p: string) => { calls.push(`${m} ${p}`); return { live: false, state: 'OFF' }; } };
  const ev = { id: EV, title: 'Đêm nhạc', saleOpensAt: new Date(Date.now() + 86_400_000).toISOString() };
  const t = waitingRoomTab(api as unknown as AdminApi, ev, data, {
    ok: () => undefined, err: () => undefined, reload: () => undefined,
    confirm: (m) => { confirms.push(m); return true; },
  });
  document.body.replaceChildren(t.el);
  return { calls, confirms, stop: t.stop };
}
const flush = async () => { for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 0)); };
const warn = () => document.querySelector<HTMLElement>('[data-warn="main-live"]');
const submit = () => document.querySelector('form[aria-label="Tạo phiên phòng chờ"]')!
  .dispatchEvent(new Event('submit', { cancelable: true }));
const posts = (calls: string[]) => calls.filter((c) => c.startsWith('POST'));
let stops: (() => void)[] = [];
afterEach(() => { stops.forEach((s) => s()); stops = []; });

describe('waiting room tab: main is live', () => {
  const mainLive = sess({ id: 'm', state: 'ACTIVE', eventId: null });

  it('creating the event\'s session warns in the page first; "Vẫn tạo phiên" creates it', async () => {
    const m = mount({ sessions: [], error: null, mainLive });
    stops.push(m.stop);
    submit();
    await flush();
    expect(posts(m.calls)).toEqual([]);
    expect(warn()).not.toBeNull();
    expect(warn()!.textContent).toContain('phải xếp hàng lại');
    expect(m.confirms).toEqual([]); // not window.confirm
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(posts(m.calls)).toEqual(['POST /admin/v1/waiting-room/sessions']);
    expect(warn()).toBeNull();
  });

  it('"Thôi" closes the warning without creating', async () => {
    const m = mount({ sessions: [], error: null, mainLive });
    stops.push(m.stop);
    submit();
    await flush();
    warn()!.querySelector<HTMLButtonElement>('[data-warn-cancel]')!.click();
    await flush();
    expect(warn()).toBeNull();
    expect(posts(m.calls)).toEqual([]);
  });

  it('opening the pre-queue of a scheduled session warns first too', async () => {
    const m = mount({ sessions: [sess({ id: 'e1', state: 'SCHEDULED', eventId: EV })], error: null, mainLive });
    stops.push(m.stop);
    document.querySelector<HTMLButtonElement>('[data-wr-action="open-prequeue"]')!.click();
    await flush();
    expect(posts(m.calls)).toEqual([]);
    expect(warn()).not.toBeNull();
    warn()!.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await flush();
    expect(posts(m.calls)).toEqual(['POST /admin/v1/waiting-room/sessions/e1/actions/open-prequeue']);
  });
});

describe('waiting room tab: a ticket type on sale before the queue opens (GO-API-58)', () => {
  it('shows the early-sale warning next to the scheduled session; nothing is blocked', () => {
    const api = { call: async () => ({ live: false, state: 'OFF' }) };
    const opensAt = new Date(Date.now() + 3_600_000).toISOString();
    const ev = { id: EV, title: 'Đêm nhạc', saleOpensAt: null,
      shows: [{ ticketTypes: [{ name: 'VIP', saleStartsAt: new Date(Date.now() - 60_000).toISOString() },
        { name: 'Vé thường', saleStartsAt: opensAt }] }] };
    const t = waitingRoomTab(api as unknown as AdminApi, ev, {
      sessions: [sess({ id: 'e1', state: 'SCHEDULED', eventId: EV, opensAt, prequeueAt: opensAt })], error: null, mainLive: null,
    }, { ok: () => undefined, err: () => undefined, reload: () => undefined, confirm: () => true });
    stops.push(t.stop);
    document.body.replaceChildren(t.el);
    const w = document.querySelector<HTMLElement>('[data-warn="early-sale"]');
    expect(w?.textContent).toBe('Vé loại VIP mở bán trước giờ mở hàng chờ — khách chỉ mua được sau khi hàng chờ mở.');
    expect(document.querySelector('[data-wr-action="open-prequeue"]')).not.toBeNull();
  });
});

describe('waiting room tab: main is not live', () => {
  it('creates at once, no warning', async () => {
    const m = mount({ sessions: [], error: null, mainLive: null });
    stops.push(m.stop);
    submit();
    await flush();
    expect(warn()).toBeNull();
    expect(posts(m.calls)).toEqual(['POST /admin/v1/waiting-room/sessions']);
  });
});
