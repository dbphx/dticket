import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AdmissionCoordinator, backoffMs, checkoutFull } from '../src/admission.js';
import { WrApiError } from '../src/queue-client.js';
import type { RedeemResp } from '../src/types.js';

class Bus { members = new Set<Ch>(); }
class Ch {
  private fns = new Set<(e: MessageEvent) => void>();
  sent: unknown[] = [];
  constructor(private bus: Bus) { bus.members.add(this); }
  postMessage(d: unknown) {
    this.sent.push(d);
    for (const m of this.bus.members) if (m !== this) setTimeout(() => m.fns.forEach((f) => f({ data: d } as MessageEvent)), 0);
  }
  addEventListener(_t: 'message', f: (e: MessageEvent) => void) { this.fns.add(f); }
  removeEventListener(_t: 'message', f: (e: MessageEvent) => void) { this.fns.delete(f); }
}

const OK: RedeemResp = { admission: 'adm.jwt', expiresAt: '2026-12-01T10:30:00.000Z' };

function tab(bus: Bus, leader: { v: boolean }, redeem: () => Promise<RedeemResp>) {
  const ch = new Ch(bus);
  const d = {
    onAdmitted: vi.fn(), onOtherTab: vi.fn(), onAuth: vi.fn(), onNotYet: vi.fn(), onError: vi.fn(), onFull: vi.fn(),
  };
  const c = new AdmissionCoordinator({ redeem, isLeader: () => leader.v, channel: ch, random: () => 0.5, ...d });
  c.start();
  return { c, ch, ...d };
}

describe('AdmissionCoordinator (leader-only redeem, review fix 3)', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it('only the leader redeems; it navigates and broadcasts the admission; the follower only shows it', async () => {
    const bus = new Bus();
    const ra = vi.fn(async () => OK);
    const rb = vi.fn(async () => OK);
    const a = tab(bus, { v: true }, ra);
    const b = tab(bus, { v: false }, rb);
    a.c.want();
    b.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(ra).toHaveBeenCalledOnce();
    expect(rb).not.toHaveBeenCalled();
    expect(a.onAdmitted).toHaveBeenCalledWith(OK);
    expect(a.ch.sent).toContainEqual(expect.objectContaining({ t: 'admission', admission: 'adm.jwt', expiresAt: OK.expiresAt }));
    expect(b.onOtherTab).toHaveBeenCalledWith({ admission: 'adm.jwt', expiresAt: OK.expiresAt });
    expect(b.onAdmitted).not.toHaveBeenCalled();
    expect(b.c.otherTab()).toEqual({ admission: 'adm.jwt', expiresAt: OK.expiresAt });
  });

  it('a follower that already saw the admission never redeems, even after it becomes the leader', async () => {
    const bus = new Bus();
    const leaderB = { v: false };
    const a = tab(bus, { v: true }, vi.fn(async () => OK));
    const rb = vi.fn(async () => OK);
    const b = tab(bus, leaderB, rb);
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    leaderB.v = true; // A navigated away; B took over polling
    b.c.want();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(rb).not.toHaveBeenCalled();
  });

  it('if the leader dies while CALLED, the new leader redeems (idempotent server-side)', async () => {
    const bus = new Bus();
    const leaderB = { v: false };
    const rb = vi.fn(async () => OK);
    const b = tab(bus, leaderB, rb);
    b.c.want();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(rb).not.toHaveBeenCalled();
    leaderB.v = true;
    b.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(rb).toHaveBeenCalledOnce();
    expect(b.onAdmitted).toHaveBeenCalledWith(OK);
  });

  it('one redeem in flight per tab however often want() is called', async () => {
    let resolve!: (r: RedeemResp) => void;
    const r = vi.fn(() => new Promise<RedeemResp>((res) => { resolve = res; }));
    const a = tab(new Bus(), { v: true }, r);
    for (let i = 0; i < 5; i++) a.c.want();
    resolve(OK);
    await vi.advanceTimersByTimeAsync(10);
    expect(r).toHaveBeenCalledOnce();
  });

  it('429: waits details.retryAfterMs, clamped to at least 250 ms', async () => {
    const r = vi.fn()
      .mockRejectedValueOnce(new WrApiError(429, 'WR_BUSY', { retryAfterMs: 10 }))
      .mockRejectedValueOnce(new WrApiError(429, 'WR_BUSY', { retryAfterMs: 700 }))
      .mockResolvedValueOnce(OK);
    const a = tab(new Bus(), { v: true }, r);
    a.c.want();
    await vi.advanceTimersByTimeAsync(249);
    expect(r).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(r).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(699);
    expect(r).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(1);
    expect(r).toHaveBeenCalledTimes(3);
    expect(a.onAdmitted).toHaveBeenCalledOnce();
  });

  it('checkout full: tells the page (with the cap) while it waits, and clears it once admitted', async () => {
    const r = vi.fn()
      .mockRejectedValueOnce(new WrApiError(429, 'WR_BUSY', { reason: 'CHECKOUT_FULL', maxActive: 1, retryAfterMs: 2000 }))
      .mockRejectedValueOnce(new WrApiError(429, 'WR_BUSY', { reason: 'RATE', retryAfterMs: 300 }))
      .mockResolvedValueOnce(OK);
    const a = tab(new Bus(), { v: true }, r);
    a.c.want();
    await vi.advanceTimersByTimeAsync(1);
    expect(a.onFull).toHaveBeenLastCalledWith({ maxActive: 1, ahead: false });
    await vi.advanceTimersByTimeAsync(2000);
    expect(a.onFull).toHaveBeenLastCalledWith(null); // the per-second valve is not "full"
    await vi.advanceTimersByTimeAsync(300);
    expect(a.onAdmitted).toHaveBeenCalledOnce();
    expect(a.onFull).toHaveBeenLastCalledWith(null);
  });

  it('checkoutFull reads only WR_BUSY CHECKOUT_FULL / QUEUE_AHEAD', () => {
    expect(checkoutFull(new WrApiError(429, 'WR_BUSY', { reason: 'CHECKOUT_FULL', maxActive: 5 }))).toEqual({ maxActive: 5, ahead: false });
    expect(checkoutFull(new WrApiError(429, 'WR_BUSY', { reason: 'CHECKOUT_FULL' }))).toEqual({ maxActive: null, ahead: false });
    // GO-API-142: a free place kept for a lower called number
    expect(checkoutFull(new WrApiError(429, 'WR_BUSY', { reason: 'QUEUE_AHEAD', maxActive: 1 }))).toEqual({ maxActive: 1, ahead: true });
    expect(checkoutFull(new WrApiError(429, 'WR_BUSY', { reason: 'RATE' }))).toBeNull();
    expect(checkoutFull(new WrApiError(409, 'WR_NOT_YET', {}))).toBeNull();
    expect(checkoutFull(new Error('x'))).toBeNull();
  });

  it('transient errors back off exponentially (3 s base, cap 15 s) and stop when leadership is lost', async () => {
    const leader = { v: true };
    const r = vi.fn(async (): Promise<RedeemResp> => { throw new WrApiError(503, 'WR_RECOVERING'); });
    const a = tab(new Bus(), leader, r);
    a.c.want();
    const at: number[] = [];
    r.mockImplementation(async () => { at.push(Date.now()); throw new WrApiError(503, 'WR_RECOVERING'); });
    const t0 = Date.now();
    await vi.advanceTimersByTimeAsync(3_000 + 6_000 + 12_000 + 15_000 + 15_000);
    expect(at.map((t) => t - t0)).toEqual([3_000, 9_000, 21_000, 36_000, 51_000]);
    leader.v = false;
    await vi.advanceTimersByTimeAsync(60_000);
    expect(at).toHaveLength(5); // after its back-off sleep a tab that lost leadership does not redeem
  });

  it('WR_NOT_YET: re-sync callback and a 3 s cool-down before trying again', async () => {
    const r = vi.fn().mockRejectedValueOnce(new WrApiError(409, 'WR_NOT_YET')).mockResolvedValue(OK);
    const a = tab(new Bus(), { v: true }, r);
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(a.onNotYet).toHaveBeenCalledOnce();
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(r).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(3_000);
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(r).toHaveBeenCalledTimes(2);
  });

  it('401 → onAuth; other errors → onError, loop ends', async () => {
    const a = tab(new Bus(), { v: true }, vi.fn().mockRejectedValue(new WrApiError(401, 'UNAUTHENTICATED')));
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(a.onAuth).toHaveBeenCalledOnce();
    const b = tab(new Bus(), { v: true }, vi.fn().mockRejectedValue(new WrApiError(410, 'WR_TICKET_EXPIRED')));
    b.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(b.onError).toHaveBeenCalledOnce();
  });
});

describe('backoffMs', () => {
  it('3 s base, doubling, ±20 % jitter, never above 15 s', () => {
    expect(backoffMs(0, () => 0.5)).toBe(3_000);
    expect(backoffMs(1, () => 0.5)).toBe(6_000);
    expect(backoffMs(2, () => 0.5)).toBe(12_000);
    expect(backoffMs(3, () => 0.5)).toBe(15_000);
    expect(backoffMs(10, () => 0.999)).toBe(15_000);
    expect(backoffMs(0, () => 0)).toBe(2_400);
    expect(backoffMs(0, () => 0.999)).toBeGreaterThan(3_500);
  });
});

describe('AdmissionCoordinator.stop (queue switch)', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it('stopped (the page moved to another queue): a redeem in flight is not handed off, none starts', async () => {
    const bus = new Bus();
    let resolve!: (r: RedeemResp) => void;
    const ra = vi.fn(() => new Promise<RedeemResp>((r) => { resolve = r; }));
    const a = tab(bus, { v: true }, ra);
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    a.c.stop();
    resolve(OK);
    await vi.advanceTimersByTimeAsync(10);
    expect(a.onAdmitted).not.toHaveBeenCalled();
    expect(a.ch.sent).not.toContainEqual(expect.objectContaining({ t: 'admission' }));
    a.c.want();
    await vi.advanceTimersByTimeAsync(10);
    expect(ra).toHaveBeenCalledOnce();
  });
});

// GO-API-132 review I5: a refused verification at redeem (BOT_CHECK_*) must not re-solve, re-ask siteverify or
// re-inject the script on every render: a cooldown of 5 s doubling to 30 s; "Thử lại" (retryNow) tries at once.
describe('AdmissionCoordinator: verification refusals cool down', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it('renders every second do not redeem again inside the cooldown; it grows 5 s → 10 s → … → 30 s', async () => {
    const redeem = vi.fn(async (): Promise<RedeemResp> => { throw new WrApiError(403, 'BOT_CHECK_FAILED', { reason: 'FLAGGED' }); });
    const a = tab(new Bus(), { v: true }, redeem);
    const renders = async (ms: number) => {
      for (let t = 0; t < ms; t += 1_000) {
        a.c.want();
        await vi.advanceTimersByTimeAsync(1_000);
      }
    };
    a.c.want();
    await vi.advanceTimersByTimeAsync(0);
    expect(redeem).toHaveBeenCalledTimes(1);
    expect(a.onError).toHaveBeenCalledTimes(1);
    expect(a.c.botCheckHeld()).toBe(true);
    await renders(4_000);
    expect(redeem).toHaveBeenCalledTimes(1); // 4 renders, no new attempt
    await renders(2_000);
    expect(redeem).toHaveBeenCalledTimes(2); // after 5 s
    await renders(9_000);
    expect(redeem).toHaveBeenCalledTimes(2); // now 10 s
    await renders(2_000);
    expect(redeem).toHaveBeenCalledTimes(3);
    const at: number[] = [];
    redeem.mockImplementation(async () => { at.push(Date.now()); throw new WrApiError(403, 'BOT_CHECK_FAILED'); });
    await renders(200_000);
    const gaps = at.slice(1).map((t, i) => t - at[i]!);
    expect(gaps.slice(-3).every((g) => g >= 30_000 && g <= 31_000)).toBe(true); // capped at 30 s, never shorter
  });

  it('"Thử lại" tries at once; success clears the hold', async () => {
    let fail = true;
    const redeem = vi.fn(async (): Promise<RedeemResp> => {
      if (fail) throw new WrApiError(0, 'BOT_CHECK_PENDING');
      return OK;
    });
    const a = tab(new Bus(), { v: true }, redeem);
    a.c.want();
    await vi.advanceTimersByTimeAsync(0);
    expect(a.c.botCheckHeld()).toBe(true);
    fail = false;
    a.c.retryNow();
    await vi.advanceTimersByTimeAsync(0);
    expect(redeem).toHaveBeenCalledTimes(2);
    expect(a.onAdmitted).toHaveBeenCalledWith(OK);
    expect(a.c.botCheckHeld()).toBe(false);
  });

  it('a 503 BOT_CHECK_UNAVAILABLE is not a refusal: retried with back-off (Retry-After), not held', async () => {
    let n = 0;
    const redeem = vi.fn(async (): Promise<RedeemResp> => {
      if (n++ === 0) throw new WrApiError(503, 'BOT_CHECK_UNAVAILABLE', {}, 2);
      return OK;
    });
    const a = tab(new Bus(), { v: true }, redeem);
    a.c.want();
    await vi.advanceTimersByTimeAsync(0);
    expect(a.c.botCheckHeld()).toBe(false);
    expect(a.onError).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(4_000);
    expect(a.onAdmitted).toHaveBeenCalledWith(OK);
  });
});
