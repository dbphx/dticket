import { describe, expect, it } from 'vitest';
import { ApiError, type AdminApi } from '../src/api.js';
import {
  earlySaleWarnings, effectiveMaxActive, gateLabel, liveLines, loadGate, settingsPatch, wrError, type GateState, type WrSession,
} from '../src/waitingroom.js';

const sess = (o: Partial<WrSession>): WrSession => ({
  id: 's', epoch: 1, state: 'ACTIVE', prequeueAt: '', opensAt: '', closesAt: null, rate: 70, maxActive: null, burst: null,
  holdBudget: 6, admissionTtlS: 900, redeemWindowS: 600, hardPause: false, messageVi: null, eventId: null, ...o,
});

describe('waiting room: ticket types on sale before the gate opens (GO-API-58)', () => {
  const now = Date.parse('2026-12-01T10:00:00Z');
  const opensAt = '2026-12-01T13:00:00Z';
  const types = [
    { name: 'VIP', saleStartsAt: '2026-12-01T12:00:00Z' },
    { name: 'Vé thường', saleStartsAt: '2026-12-01T13:00:00Z' },
    { name: 'VIP', saleStartsAt: '2026-12-01T12:30:00Z' }, // same name in another show: one line
  ];
  it('warns for each type whose sale starts before the gate opens, informational wording', () => {
    expect(earlySaleWarnings(types, sess({ state: 'SCHEDULED', opensAt }), now)).toEqual([
      'Vé loại VIP mở bán trước giờ mở hàng chờ — khách chỉ mua được sau khi hàng chờ mở.',
    ]);
  });
  it('no gate, an ENDED one, or a gate already open: no warning', () => {
    expect(earlySaleWarnings(types, null, now)).toEqual([]);
    expect(earlySaleWarnings(types, sess({ state: 'ENDED', opensAt }), now)).toEqual([]);
    // switched on after the sale started: it opened at once, nobody waits for it
    expect(earlySaleWarnings(types, sess({ state: 'ACTIVE', opensAt: '2026-12-01T09:00:00Z' }), now)).toEqual([]);
    expect(earlySaleWarnings(types, sess({ state: 'SCHEDULED', opensAt }), Date.parse(opensAt) + 1)).toEqual([]);
  });
});

describe('waiting room: the switch and the numbers', () => {
  it('labels the switch', () => {
    expect(gateLabel(true)).toBe('Phòng chờ: Đang bật');
    expect(gateLabel(false)).toBe('Phòng chờ: Đang tắt');
  });
  it('buying = through the room + already inside; the cap is the queue\'s, else rate × 300', () => {
    expect(liveLines({ waiting: 12, activeAdmissions: 30, carried: 5, maxActive: 100 }, sess({}))).toEqual({
      waiting: 'Đang chờ: 12', buying: 'Đang mua: 35 / 100', split: 'qua phòng chờ: 30 · vào trước khi bật: 5',
    });
    expect(liveLines({ waiting: 0, activeAdmissions: 0, carried: 0, maxActive: 0 }, sess({ rate: 10 })).buying).toBe('Đang mua: 0 / 3000');
    expect(effectiveMaxActive({ maxActive: 100, rate: 70 })).toBe(100);
  });
});

describe('waiting room: the settings', () => {
  const s = sess({ maxActive: 50, rate: 70, burst: null, admissionTtlS: 900 });
  const base = { maxActive: '50', rate: '70', burst: '', ttlMin: '15' };
  it('sends only what changed; minutes → seconds; empty = derived (null)', () => {
    expect(settingsPatch(base, s)).toEqual({ body: {} });
    expect(settingsPatch({ ...base, maxActive: '80', ttlMin: '10' }, s)).toEqual({ body: { maxActive: 80, admissionTtlS: 600 } });
    expect(settingsPatch({ ...base, maxActive: '', burst: '40', rate: '20' }, s)).toEqual({ body: { maxActive: null, burst: 40, rate: 20 } });
  });
  it('refuses bad input with a reason', () => {
    expect(settingsPatch({ ...base, maxActive: '0' }, s)).toHaveProperty('error');
    expect(settingsPatch({ ...base, rate: '2001' }, s)).toHaveProperty('error');
    expect(settingsPatch({ ...base, burst: '-1' }, s)).toHaveProperty('error');
    expect(settingsPatch({ ...base, ttlMin: '0' }, s)).toHaveProperty('error');
  });
});

describe('waiting room: errors and loading', () => {
  it('explains the switch errors', () => {
    expect(wrError(new ApiError(409, 'EVENT_NOT_SELLABLE', { status: 'DRAFT' }))).toBe('Sự kiện phải được xuất bản hoặc đang bán để bật phòng chờ.');
    expect(wrError(new ApiError(409, 'CONFLICT', { reason: 'GATE_SWITCHING' }))).toContain('Tải lại trang');
    expect(wrError(new ApiError(503, 'EVENT_STATE_PENDING', {}))).toBe('Sự kiện vừa cập nhật, thử lại sau vài giây.');
  });
  it("reads this event's gate", async () => {
    const calls: string[] = [];
    const gate: GateState = { on: false, session: null, live: { waiting: 0, activeAdmissions: 0, carried: 0, maxActive: 0 } };
    const api = { call: async (m: string, p: string) => { calls.push(`${m} ${p}`); return gate; } };
    expect(await loadGate(api as unknown as AdminApi, 'e 1')).toEqual({ gate, error: null });
    expect(calls).toEqual(['GET /admin/v1/waiting-room/events/e%201']);
    const bad = { call: async () => { throw new ApiError(503, 'WR_RECOVERING'); } };
    expect((await loadGate(bad as unknown as AdminApi, 'e1')).gate).toBeNull();
  });
});
