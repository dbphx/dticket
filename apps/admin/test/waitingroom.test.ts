import { describe, expect, it } from 'vitest';
import { ApiError, type AdminApi } from '../src/api.js';
import {
  causePersistsText, earlySaleWarnings, effectiveMaxActive, gateLabel, liveLines, loadGate, queueStatus, settingsPatch, vnClock, wrError,
  type GateState, type QueueHealth, type WrSession,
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

describe('waiting room: the queue status line (GO-API-136)', () => {
  const ok: QueueHealth = { pg: 'ok', redis: 'ok', writerLagMs: 0, hardPause: null, autoResume: null };
  const auto = (reason: string, autoResume: QueueHealth['autoResume'] = null): QueueHealth => ({
    ...ok, hardPause: { on: true, auto: true, reason, since: '2026-12-04T06:14:00.000Z' }, autoResume,
  });
  it('calling: ACTIVE / DRAINING; before opensAt: taking people in', () => {
    expect(queueStatus(ok, sess({}))).toEqual({ tone: 'ok', canResume: false, text: 'Hàng chờ: Đang gọi số' });
    expect(queueStatus(ok, sess({ state: 'DRAINING' })).text).toBe('Hàng chờ: Đang gọi số');
    expect(queueStatus(ok, sess({ state: 'PREQUEUE' })).text).toBe('Hàng chờ: Đang nhận người, chưa tới giờ gọi số');
  });
  it('automatic pause: waits for Postgres, says when it resumes by itself (Vietnam time)', () => {
    expect(queueStatus(auto('PG_UNWRITABLE'), sess({}))).toEqual({ tone: 'warn', canResume: true, text: 'Tạm dừng — chờ Postgres ổn định' });
    const h = auto('PG_UNWRITABLE', { healthySince: '2026-12-06T03:00:00.000Z', resumesAt: '2026-12-06T03:01:05.000Z' });
    expect(queueStatus(h, sess({})).text).toBe('Tạm dừng — chờ Postgres ổn định, tự tiếp tục lúc 10:01:05');
    expect(queueStatus(auto('WRITER_LAG'), sess({})).text).toBe('Tạm dừng — chờ hệ thống ghi vé bắt kịp');
  });
  it('manual pause; PAUSED by the organiser', () => {
    const manual: QueueHealth = { ...ok, hardPause: { on: true, auto: false, reason: 'MANUAL', since: null } };
    expect(queueStatus(manual, sess({ state: 'PAUSED', hardPause: true }))).toEqual({ tone: 'warn', canResume: true, text: 'Tạm dừng thủ công' });
    expect(queueStatus(ok, sess({ state: 'PAUSED' })).canResume).toBe(true);
  });
  it('no leader report (pg unknown): never the green "Đang gọi số" (review)', () => {
    expect(queueStatus({ ...ok, pg: 'unknown' }, sess({}))).toEqual({ tone: 'warn', canResume: false,
      text: 'Không có bộ điều khiển — chưa rõ hàng chờ có đang gọi số' });
    expect(queueStatus({ ...auto('PG_UNWRITABLE'), pg: 'unknown' }, sess({}))).toMatchObject({ tone: 'warn', canResume: true,
      text: 'Không có bộ điều khiển — chưa rõ hàng chờ có đang gọi số' });
    // a manual pause is known from PG alone
    const manual: QueueHealth = { ...ok, pg: 'unknown', hardPause: { on: true, auto: false, reason: 'MANUAL', since: null } };
    expect(queueStatus(manual, sess({ state: 'PAUSED', hardPause: true })).text).toBe('Tạm dừng thủ công');
  });
  it('Postgres down with a manual pause never promises to resume by itself (review)', () => {
    const manual: QueueHealth = { ...ok, pg: 'down', hardPause: { on: true, auto: false, reason: 'MANUAL', since: null } };
    const st = queueStatus(manual, sess({ state: 'PAUSED', hardPause: true }));
    expect(st).toEqual({ tone: 'err', canResume: true, text: 'Mất kết nối Postgres — hàng chờ đang tạm dừng thủ công' });
    expect(st.text).not.toContain('tự tiếp tục');
  });
  it('Postgres down wins; Redis down cannot resume', () => {
    expect(queueStatus({ ...auto('PG_UNWRITABLE'), pg: 'down' }, sess({}))).toEqual({ tone: 'err', canResume: true,
      text: 'Mất kết nối Postgres — hàng chờ tạm dừng, sẽ tự tiếp tục khi Postgres ổn định' });
    expect(queueStatus({ ...ok, pg: 'down' }, sess({})).text).toBe('Mất kết nối Postgres');
    expect(queueStatus({ ...ok, redis: 'down' }, sess({}))).toMatchObject({ tone: 'err', canResume: false });
  });
  it('no health block (older API): the session\'s hardPause still shows a pause', () => {
    expect(queueStatus(undefined, sess({ hardPause: true }))).toMatchObject({ tone: 'warn', canResume: true });
    expect(queueStatus(undefined, sess({})).text).toBe('Hàng chờ: Đang gọi số');
  });
  it('vnClock and the CAUSE_PERSISTS reason', () => {
    expect(vnClock('2026-12-04T17:05:09.000Z')).toBe('00:05:09');
    expect(vnClock('nope')).toBe('—');
    expect(causePersistsText({ writerLagMs: 45_000, limitMs: 30_000 })).toContain('chậm 45 giây (giới hạn 30 giây)');
    expect(wrError(new ApiError(409, 'CONFLICT', { reason: 'CAUSE_PERSISTS', writerLagMs: 45_000, limitMs: 30_000 }))).toContain('Vẫn tiếp tục gọi số?');
  });
});
