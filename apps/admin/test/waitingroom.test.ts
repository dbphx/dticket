import { describe, expect, it } from 'vitest';
import { ApiError, type AdminApi } from '../src/api.js';
import {
  actionsFor, createBody, earlySaleWarnings, effectiveMaxActive, formatEta, liveSession, loadSessions, sessionsOf, wrError, wrStateLabel, type WrSession,
} from '../src/waitingroom.js';

const sess = (o: Partial<WrSession>): WrSession => ({
  id: 's', epoch: 1, state: 'ENDED', prequeueAt: '', opensAt: '', closesAt: null, rate: 70, maxActive: null, burst: null,
  holdBudget: 6, admissionTtlS: 900, redeemWindowS: 600, hardPause: false, messageVi: null, eventId: null, ...o,
});

describe('waiting room: ticket types on sale before the event queue opens (GO-API-58)', () => {
  const opensAt = '2026-12-01T13:00:00Z';
  const types = [
    { name: 'VIP', saleStartsAt: '2026-12-01T12:00:00Z' },
    { name: 'Vé thường', saleStartsAt: '2026-12-01T13:00:00Z' },
    { name: 'VIP', saleStartsAt: '2026-12-01T12:30:00Z' }, // same name in another show: one line
  ];
  it('warns for each type whose sale starts before opensAt, informational wording', () => {
    expect(earlySaleWarnings(types, sess({ state: 'SCHEDULED', opensAt }))).toEqual([
      'Vé loại VIP mở bán trước giờ mở hàng chờ — khách chỉ mua được sau khi hàng chờ mở.',
    ]);
  });
  it('no session, an ENDED one, or every sale starting at/after opensAt: no warning', () => {
    expect(earlySaleWarnings(types, null)).toEqual([]);
    expect(earlySaleWarnings(types, sess({ state: 'ENDED', opensAt }))).toEqual([]);
    expect(earlySaleWarnings(types, sess({ state: 'ACTIVE', opensAt: '2026-12-01T11:00:00Z' }))).toEqual([]);
  });
});

describe('waiting room: which session belongs to the event', () => {
  const all = [sess({ id: 'a', epoch: 1, eventId: 'e1' }), sess({ id: 'b', epoch: 3, eventId: 'e1', state: 'ACTIVE' }),
    sess({ id: 'c', epoch: 2, eventId: 'e2' })];
  it('filters by event, newest first', () => {
    expect(sessionsOf(all, 'e1').map((s) => s.id)).toEqual(['b', 'a']);
    expect(sessionsOf(all, 'e3')).toEqual([]);
  });
  it("finds the event's live session (one per event queue), ignoring other events", () => {
    expect(liveSession(sessionsOf(all, 'e1'))!.id).toBe('b');
    expect(liveSession(sessionsOf(all, 'e2'))).toBeNull();
    expect(liveSession([sess({})])).toBeNull();
  });
});

describe('waiting room: actions per state', () => {
  const names = (st: string, hp = false) => actionsFor(st, hp).map((a) => a.action);
  it('offers what the service accepts', () => {
    expect(names('SCHEDULED')).toEqual(['open-prequeue', 'end']);
    expect(names('PREQUEUE')).toEqual(['open', 'end']);
    expect(names('ACTIVE')).toEqual(['pause', 'drain', 'end']);
    expect(names('ACTIVE', true)).toEqual(['resume', 'drain', 'end']);
    expect(names('PAUSED')).toEqual(['resume', 'drain', 'end']);
    expect(names('DRAINING')).toEqual(['end']);
    expect(names('ENDED')).toEqual([]);
    expect(actionsFor('ACTIVE', false).find((a) => a.action === 'end')!.confirm).toBeTruthy();
  });
  it('labels states in plain words', () => {
    expect(wrStateLabel('ACTIVE')).toBe('Đang gọi khách vào mua');
    expect(wrStateLabel('X')).toBe('X');
  });
});

describe('waiting room: the create form', () => {
  const now = Date.parse('2026-12-01T00:00:00Z');
  const base = { opensAt: '2026-12-01T20:00', prequeueMin: '15', rate: '70', maxActive: '', ttlMin: '15', message: '' };
  it('builds the session body for this event (Vietnam time, minutes → seconds)', () => {
    const r = createBody({ ...base, maxActive: '500', message: '  Mở lúc 20:00 ' }, 'ev-1', now);
    expect(r).toEqual({ body: {
      eventId: 'ev-1', opensAt: '2026-12-01T13:00:00.000Z', prequeueAt: '2026-12-01T12:45:00.000Z', rate: 70,
      admissionTtlS: 900, maxActive: 500, messageVi: 'Mở lúc 20:00',
    } });
  });
  it('leaves maxActive out when empty (the queue derives it from rate)', () => {
    const r = createBody(base, 'ev-1', now) as { body: Record<string, unknown> };
    expect(r.body).not.toHaveProperty('maxActive');
    expect(r.body).not.toHaveProperty('messageVi');
  });
  it('never opens the pre-queue in the past', () => {
    const r = createBody({ ...base, opensAt: '2026-12-01T07:05', prequeueMin: '60' }, 'ev-1', now) as { body: Record<string, unknown> };
    expect(r.body.prequeueAt).toBe(new Date(now).toISOString());
  });
  it('refuses bad input with a reason', () => {
    expect(createBody({ ...base, opensAt: '' }, 'e', now)).toHaveProperty('error');
    expect(createBody({ ...base, opensAt: '2026-11-30T20:00' }, 'e', now)).toEqual({ error: 'Giờ mở cửa phải ở tương lai.' });
    expect(createBody({ ...base, rate: '0' }, 'e', now)).toHaveProperty('error');
    expect(createBody({ ...base, rate: '2001' }, 'e', now)).toHaveProperty('error');
    expect(createBody({ ...base, maxActive: '-3' }, 'e', now)).toHaveProperty('error');
    expect(createBody({ ...base, ttlMin: '0' }, 'e', now)).toHaveProperty('error');
    expect(createBody({ ...base, prequeueMin: 'x' }, 'e', now)).toHaveProperty('error');
  });
});

describe('waiting room: numbers and errors', () => {
  it('formats the ETA', () => {
    expect(formatEta(null)).toBe('—');
    expect(formatEta(30)).toBe('dưới 1 phút');
    expect(formatEta(300)).toBe('khoảng 5 phút');
    expect(formatEta(5400)).toBe('khoảng 1 giờ 30 phút');
  });
  it('maxActive defaults to rate × 300', () => {
    expect(effectiveMaxActive({ maxActive: null, rate: 70 })).toBe(21000);
    expect(effectiveMaxActive({ maxActive: 100, rate: 70 })).toBe(100);
  });
  it('explains the queue conflicts', () => {
    expect(wrError(new ApiError(409, 'CONFLICT', { reason: 'LIVE_SESSION_EXISTS' }))).toContain('Sự kiện này đang có một phiên phòng chờ khác');
    expect(wrError(new ApiError(409, 'CONFLICT', { reason: 'QUEUE_NOT_EMPTY', waiting: 12 }))).toContain('12 người');
    expect(wrError(new ApiError(409, 'CONFLICT', { reason: 'BAD_STATE', state: 'ENDED' }))).toContain('Đã kết thúc');
  });
});

describe('waiting room: loading', () => {
  it("asks the server for this event's sessions only", async () => {
    const calls: string[] = [];
    const main = [sess({ id: 'm0', epoch: 1 }), sess({ id: 'm1', epoch: 2, state: 'ACTIVE' })];
    const api = { call: async (m: string, p: string) => {
      calls.push(`${m} ${p}`);
      return { sessions: p.endsWith('queueId=main') ? main : [sess({ id: 'x', eventId: 'e 1' })] };
    } };
    const r = await loadSessions(api as unknown as AdminApi, 'e 1');
    expect(calls.sort()).toEqual(['GET /admin/v1/waiting-room/sessions?eventId=e%201', 'GET /admin/v1/waiting-room/sessions?queueId=main']);
    expect(r).toEqual({ sessions: [sess({ id: 'x', eventId: 'e 1' })], error: null, mainLive: main[1] });
  });
  it('main unreadable: no main session known (the tab still works)', async () => {
    const api = { call: async (_m: string, p: string) => {
      if (p.endsWith('queueId=main')) throw new ApiError(503, 'WR_RECOVERING');
      return { sessions: [] };
    } };
    expect(await loadSessions(api as unknown as AdminApi, 'e1')).toEqual({ sessions: [], error: null, mainLive: null });
  });
});
