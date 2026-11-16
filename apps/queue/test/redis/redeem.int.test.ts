import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { helpers, startCtx, stopCtx, type Ctx, type Helpers } from './helpers.js';
import type { WrStore } from '../../src/redis/store.js';

let ctx: Ctx;
let h: Helpers;
let store: WrStore;
const setCfg = (...a: Parameters<Helpers['setCfg']>) => h.setCfg(...a);

beforeAll(async () => {
  ctx = await startCtx();
  h = helpers(ctx.redis);
  store = ctx.store;
}, 120_000);
afterAll(() => stopCtx(ctx));
beforeEach(async () => {
  await ctx.redis.flushdb();
  await setCfg({ state: 'ACTIVE' });
});

/** cid holds `seq`, N has reached `seq` at activeClock `calledAt`, clock now at `now`. */
async function called(cid: string, seq: number, calledAt = 0, now = calledAt) {
  await h.putEntry(cid, { seq, status: 'WAITING' });
  await h.setServing(seq);
  await h.addPassed(calledAt, seq);
  await h.setActiveClock(now);
}

async function redisSec(): Promise<number> {
  const [s] = await ctx.redis.time();
  return Number(s);
}

describe('redeem (§7.3 steps 1–12)', () => {
  it('reserves an admission: ZADD active, status ADMITTED without JWT, exp from Redis TIME', async () => {
    await called('c1', 1);
    const before = Date.now();
    const r = await store.redeem('c1', 1, 'j1');
    expect(r).toMatchObject({ kind: 'RESERVED', jti: 'j1' });
    const exp = (r as any).exp as number;
    expect(exp).toBeGreaterThanOrEqual(before + 900_000 - 2_000);
    expect(exp).toBeLessThanOrEqual(Date.now() + 900_000 + 2_000);
    expect(await ctx.redis.zscore(h.k.active, 'j1')).toBe(String(exp));
    expect(await store.getEntry('c1')).toEqual({
      seq: 1, status: 'ADMITTED', firstTryAt: 0, jti: 'j1', admExp: exp, admJwt: null, holdsUsed: 0,
    });
  });

  it('W5: redeem with stale ticket seq → WR_TICKET_STALE with details.ticket seq', async () => {
    await called('c1', 3);
    expect(await store.redeem('c1', 2, 'j1')).toEqual({
      kind: 'ERROR', code: 'WR_TICKET_STALE', details: { seq: 3 },
    });
    expect(await ctx.redis.zcard(h.k.active)).toBe(0);
  });

  it('redeem order: revoked > admitted-existing > used/abandoned/expired > null seq > stale > not yet > paused > expired-window', async () => {
    const live = Date.now() + 600_000;
    // 1 beats 2: revoked even though holding a live admission
    await h.putEntry('a', { seq: 1, status: 'ADMITTED', jti: 'ja', admExp: live, admJwt: 'jwt-a' });
    await h.revokeCid('a');
    expect(await store.redeem('a', 1, 'x')).toMatchObject({ code: 'WR_REVOKED' });
    await h.putEntry('a2', { seq: 1, status: 'REVOKED' });
    expect(await store.redeem('a2', 1, 'x')).toMatchObject({ code: 'WR_REVOKED' });

    // 2 beats 5: admitted-existing even with a stale ticket
    await h.putEntry('b', { seq: 1, status: 'ADMITTED', jti: 'jb', admExp: live, admJwt: 'jwt-b' });
    expect(await store.redeem('b', 99, 'x')).toEqual({ kind: 'ADMITTED_EXISTING', admJwt: 'jwt-b' });

    // 3 beats 5: used/abandoned/expired even with a stale ticket
    for (const status of ['USED_UP', 'ABANDONED', 'EXPIRED'] as const) {
      await h.putEntry('c', { seq: 1, status });
      expect(await store.redeem('c', 99, 'x')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    }
    // an ADMITTED entry whose admission ran out counts as USED_UP
    await h.putEntry('c2', { seq: 1, status: 'ADMITTED', jti: 'jc', admExp: Date.now() - 60_000, admJwt: 'j' });
    expect(await store.redeem('c2', 1, 'x')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    expect((await store.getEntry('c2'))?.status).toBe('USED_UP');

    // 4 beats 5: null seq (pre-queue) even with a ticket seq
    await h.putEntry('d', { seq: null, status: 'PRE' });
    expect(await store.redeem('d', 5, 'x')).toMatchObject({ code: 'WR_NOT_YET' });

    // 5 beats 6: stale even though seq > serving
    await h.setServing(10);
    await h.putEntry('e', { seq: 20, status: 'WAITING' });
    expect(await store.redeem('e', 19, 'x')).toMatchObject({ code: 'WR_TICKET_STALE', details: { seq: 20 } });

    // 6 beats 7: not yet even while hard-paused
    await h.patchCfg({ state: 'PAUSED', hardPause: true });
    expect(await store.redeem('e', 20, 'x')).toEqual({
      kind: 'ERROR', code: 'WR_NOT_YET', details: { serving: 10 },
    });

    // 7 beats 8: paused even when the window has run out
    await h.addPassed(0, 10);
    await h.setActiveClock(10_000_000);
    await h.putEntry('f', { seq: 5, status: 'WAITING' });
    expect(await store.redeem('f', 5, 'x')).toMatchObject({ code: 'WR_PAUSED' });
    await h.patchCfg({ state: 'ACTIVE', hardPause: false, brakeFactor: 0 });
    expect(await store.redeem('f', 5, 'x')).toMatchObject({ code: 'WR_PAUSED' });
    expect((await store.getEntry('f'))?.firstTryAt).toBeNull();

    // 8 beats 10: expired even when active is full
    await h.patchCfg({ brakeFactor: 1, maxActive: 0 });
    expect(await store.redeem('f', 5, 'x')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    expect((await store.getEntry('f'))?.status).toBe('EXPIRED');
    expect(await ctx.redis.zcard(h.k.active)).toBe(0);
  });

  it('state and cfg gates: missing cfg / RECOVERING → WR_RECOVERING, OFF → WR_OFF, missing entry → WR_TICKET_EXPIRED', async () => {
    await called('c1', 1);
    await h.patchCfg({ state: 'RECOVERING' });
    expect(await store.redeem('c1', 1, 'x')).toMatchObject({ code: 'WR_RECOVERING' });
    await h.patchCfg({ state: 'OFF' });
    expect(await store.redeem('c1', 1, 'x')).toMatchObject({ code: 'WR_OFF' });
    await ctx.redis.del(h.k.cfg);
    expect(await store.redeem('c1', 1, 'x')).toMatchObject({ code: 'WR_RECOVERING' });
    await setCfg({ state: 'ACTIVE' });
    expect(await store.redeem('nobody', 1, 'x')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    // PREQUEUE / OPENING: nobody is called yet
    for (const state of ['PREQUEUE', 'OPENING'] as const) {
      await h.patchCfg({ state });
      expect(await store.redeem('c1', 1, 'x')).toMatchObject({ code: 'WR_NOT_YET' });
    }
  });

  it('W8: bucket allows <= burst + rate*t under 5000 concurrent redeems', async () => {
    const rate = 100;
    const burst = 50;
    await setCfg({ state: 'ACTIVE', rate, burst, maxActive: 1_000_000 });
    const n = 5000;
    const p = ctx.redis.pipeline();
    for (let i = 1; i <= n; i++) {
      p.hset(h.k.entry(`c${i}`), { seq: String(i), status: 'WAITING', firstTryAt: '', jti: '', admExp: '', admJwt: '', holdsUsed: '0' });
    }
    await p.exec();
    await h.setServing(n);
    await h.addPassed(0, n);
    await h.setActiveClock(0);

    const t0 = performance.now();
    const r = await Promise.all(Array.from({ length: n }, (_, i) => store.redeem(`c${i + 1}`, i + 1, `j${i + 1}`)));
    const t = (performance.now() - t0) / 1000;

    const ok = r.filter((x) => x.kind === 'RESERVED').length;
    const busy = r.filter((x) => x.kind === 'ERROR' && x.code === 'WR_BUSY').length;
    expect(ok + busy).toBe(n);
    expect(ok).toBeGreaterThanOrEqual(burst);
    expect(ok).toBeLessThanOrEqual(Math.floor(burst + rate * t));
    expect(await ctx.redis.zcard(h.k.active)).toBe(ok);
  }, 60_000);

  it('bucket refills at rate × brakeFactor, capped at burst', async () => {
    await setCfg({ state: 'ACTIVE', rate: 10, burst: 2, brakeFactor: 0.5 });
    await h.setServing(100);
    await h.addPassed(0, 100);
    for (let i = 1; i <= 4; i++) await h.putEntry(`c${i}`, { seq: i, status: 'WAITING' });
    // bucket was idle a long time: capped at burst = 2
    await ctx.redis.hset(h.k.bucket1, { tokens: '0', ts: String(Date.now() - 3_600_000) });
    expect((await store.redeem('c1', 1, 'j1')).kind).toBe('RESERVED');
    expect((await store.redeem('c2', 2, 'j2')).kind).toBe('RESERVED');
    expect(await store.redeem('c3', 3, 'j3')).toMatchObject({ kind: 'ERROR', code: 'WR_BUSY' });
    // effective rate 5/s → one token per 200 ms
    await new Promise((res) => setTimeout(res, 260));
    expect((await store.redeem('c3', 3, 'j3')).kind).toBe('RESERVED');
    expect(await store.redeem('c4', 4, 'j4')).toMatchObject({ kind: 'ERROR', code: 'WR_BUSY' });
  });

  it('W9: hard pause does not consume redeemWindow (activeClock frozen)', async () => {
    // call number 10, advance activeClock 100 s, stop counting for 1200 s, advance 100 s more → redeem OK
    expect(await store.acquireLeader('L', 10_000)).toBe(true);
    for (let i = 1; i <= 10; i++) await store.join(`c${i}`, null);
    expect(await store.advance('L', 10, 0, true)).toEqual({ serving: 10, activeClock: 0 });
    await store.advance('L', 0, 100_000, true);
    await h.patchCfg({ state: 'PAUSED', hardPause: true });
    expect(await store.redeem('c10', 10, 'j')).toMatchObject({ code: 'WR_PAUSED' });
    expect(await store.advance('L', 0, 1_200_000, false)).toEqual({ serving: 10, activeClock: 100_000 });
    await h.patchCfg({ state: 'ACTIVE', hardPause: false });
    expect(await store.advance('L', 0, 100_000, true)).toEqual({ serving: 10, activeClock: 200_000 });
    expect(await store.redeem('c10', 10, 'j')).toMatchObject({ kind: 'RESERVED' });
    // control: with the clock counting through the pause the window would be gone
    await store.advance('L', 0, 1_200_000, true);
    expect(await store.redeem('c9', 9, 'j9')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
  });

  it('429 retries never expire once first try is inside window', async () => {
    await setCfg({ state: 'ACTIVE', maxActive: 0 });
    await called('c1', 1, 0, 500_000);
    expect(await store.redeem('c1', 1, 'j')).toMatchObject({ kind: 'ERROR', code: 'WR_BUSY' });
    expect((await store.getEntry('c1'))?.firstTryAt).toBe(500_000);
    await h.setActiveClock(5_000_000);
    expect(await store.redeem('c1', 1, 'j')).toMatchObject({ kind: 'ERROR', code: 'WR_BUSY' });
    expect((await store.getEntry('c1'))?.firstTryAt).toBe(500_000);
    // also via an empty bucket (step 11)
    await h.patchCfg({ maxActive: 10, rate: 0, burst: 0 });
    expect(await store.redeem('c1', 1, 'j')).toMatchObject({ kind: 'ERROR', code: 'WR_BUSY' });
    await h.patchCfg({ rate: 70, burst: 140 });
    await ctx.redis.del(h.k.bucket1);
    expect(await store.redeem('c1', 1, 'j')).toMatchObject({ kind: 'RESERVED' });
    // a first try after the window still expires
    await called('c2', 2, 0, 600_001);
    expect(await store.redeem('c2', 2, 'j2')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
  });

  it('expired admissions do not count against maxActive', async () => {
    await setCfg({ state: 'ACTIVE', maxActive: 1 });
    await called('c1', 1);
    await ctx.redis.zadd(h.k.active, Date.now() - 1_000, 'old');
    expect((await store.redeem('c1', 1, 'j1')).kind).toBe('RESERVED');
    await h.putEntry('c2', { seq: 1, status: 'WAITING' });
    expect(await store.redeem('c2', 1, 'j2')).toMatchObject({ kind: 'ERROR', code: 'WR_BUSY' });
  });

  it('redeem idempotent: second call returns same admJwt after commitAdmission', async () => {
    await called('c1', 1);
    const r = await store.redeem('c1', 1, 'j1');
    expect(r.kind).toBe('RESERVED');
    // between reserve and commit: PENDING (HTTP settles it from PG), nothing new reserved
    expect(await store.redeem('c1', 1, 'j2')).toEqual({ kind: 'PENDING', jti: 'j1', seq: 1, reservedAt: expect.any(Number) });
    expect(await store.pendingAdmission('c1')).toEqual({ jti: 'j1', seq: 1, reservedAt: expect.any(Number) });
    await store.commitAdmission('c1', 'j1', 'jwt-1');
    expect(await store.redeem('c1', 1, 'j3')).toEqual({ kind: 'ADMITTED_EXISTING', admJwt: 'jwt-1' });
    expect(await store.redeem('c1', 1, 'j4')).toEqual({ kind: 'ADMITTED_EXISTING', admJwt: 'jwt-1' });
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['j1']);
    // commit with a different jti is ignored
    await store.commitAdmission('c1', 'other', 'jwt-x');
    expect((await store.getEntry('c1'))?.admJwt).toBe('jwt-1');
  });

  it('rollbackAdmission frees the slot and returns the entry to WAITING', async () => {
    await called('c1', 1, 0, 1_000);
    await store.redeem('c1', 1, 'j1');
    await store.rollbackAdmission('c1', 'j1');
    expect(await ctx.redis.zcard(h.k.active)).toBe(0);
    expect(await store.getEntry('c1')).toEqual({
      seq: 1, status: 'WAITING', firstTryAt: 1_000, jti: null, admExp: null, admJwt: null, holdsUsed: 0,
    });
    expect(await store.redeem('c1', 1, 'j2')).toMatchObject({ kind: 'RESERVED', jti: 'j2' });
    // rollback of a stale jti does not touch the newer admission
    await store.rollbackAdmission('c1', 'j1');
    expect((await store.getEntry('c1'))?.jti).toBe('j2');
  });

  it('Review#5: e:{cid} TTL is refreshed on write and >= 23h', async () => {
    const minTtl = 23 * 3600;
    await store.join('c1', null);
    const key = h.k.entry('c1');
    expect(await ctx.redis.ttl(key)).toBeGreaterThanOrEqual(minTtl);
    await h.setServing(1);
    await h.addPassed(0, 1);
    await ctx.redis.expire(key, 100);
    expect((await store.redeem('c1', 1, 'j1')).kind).toBe('RESERVED');
    expect(await ctx.redis.ttl(key)).toBeGreaterThanOrEqual(minTtl);
    // rollback only undoes an uncommitted reservation (Task 9 fix 2), so it runs before the commit
    await ctx.redis.expire(key, 100);
    expect(await store.rollbackAdmission('c1', 'j1')).toBe(true);
    expect(await ctx.redis.ttl(key)).toBeGreaterThanOrEqual(minTtl);
    expect((await store.redeem('c1', 1, 'j2')).kind).toBe('RESERVED');
    await ctx.redis.expire(key, 100);
    await store.commitAdmission('c1', 'j2', 'jwt');
    expect(await ctx.redis.ttl(key)).toBeGreaterThanOrEqual(minTtl);
    await store.join('c2', null);
    const key2 = h.k.entry('c2');
    await ctx.redis.expire(key2, 100);
    await store.leave('c2');
    expect(await ctx.redis.ttl(key2)).toBeGreaterThanOrEqual(minTtl);
  });

  it('counts redeems and redeem429 in per-second stats', async () => {
    await setCfg({ state: 'ACTIVE', maxActive: 1 });
    await called('c1', 1);
    await h.putEntry('c2', { seq: 1, status: 'WAITING' });
    const s = await redisSec();
    await store.redeem('c1', 1, 'j1');
    await store.redeem('c2', 1, 'j2');
    const w = await store.statsWindow(s - 2, s + 2);
    expect(w.redeems).toBe(1);
    expect(w.redeem429).toBe(1);
    const ttl = await ctx.redis.ttl(h.k.stats(s));
    expect(ttl === -2 || (ttl > 3500 && ttl <= 3600)).toBe(true);
  });

  it('Task 9 fix: meta reports a newly set firstTryAt and the ADMITTED → USED_UP flip', async () => {
    await called('c1', 1, 0, 5_000);
    await ctx.redis.hset(h.k.bucket1, 'tokens', '0', 'ts', String(Date.now() + 60_000));
    expect(await store.redeem('c1', 1, 'j1')).toEqual({ kind: 'ERROR', code: 'WR_BUSY', firstTryAt: 5_000 });
    expect(await store.redeem('c1', 1, 'j1')).toEqual({ kind: 'ERROR', code: 'WR_BUSY' });
    await h.putEntry('c2', { seq: 1, status: 'ADMITTED', jti: 'old', admExp: Date.now() - 60_000, admJwt: 'jwt' });
    expect(await store.redeem('c2', 1, 'x')).toEqual({ kind: 'ERROR', code: 'WR_TICKET_EXPIRED', usedUp: true });
  });

  it('Task 9 fix: settleAdmission swaps the reservation for the PG admission, only while it is current', async () => {
    await called('c1', 1);
    expect((await store.redeem('c1', 1, 'res')).kind).toBe('RESERVED');
    const exp = Date.now() + 500_000;
    expect(await store.settleAdmission('c1', 'other', { jti: 'pg', expMs: exp, token: 't' })).toBe(false);
    expect(await store.settleAdmission('c1', 'res', { jti: 'pg', expMs: exp, token: 't' })).toBe(true);
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['pg']);
    expect(await store.getEntry('c1')).toMatchObject({ status: 'ADMITTED', jti: 'pg', admExp: exp, admJwt: 't' });
    expect(await store.pendingAdmission('c1')).toBeNull();
    expect(await store.commitAdmission('c1', 'res', 'x')).toBe(false);
  });

  it('Task 9 fix 2: rollback after commit is a no-op (entry and active untouched)', async () => {
    await called('c1', 1);
    expect((await store.redeem('c1', 1, 'j1')).kind).toBe('RESERVED');
    expect(await store.commitAdmission('c1', 'j1', 'jwt-1')).toBe(true);
    expect(await store.rollbackAdmission('c1', 'j1')).toBe(false);
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['j1']);
    expect(await store.getEntry('c1')).toMatchObject({ status: 'ADMITTED', jti: 'j1', admJwt: 'jwt-1' });
    // an uncommitted reservation still rolls back
    await called('c2', 1);
    await store.redeem('c2', 1, 'j2');
    expect(await store.rollbackAdmission('c2', 'j2')).toBe(true);
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['j1']);
  });

  it('Task 9 fix 2: releaseReservation ends an uncommitted reservation and frees its slot', async () => {
    await called('c1', 1);
    await store.redeem('c1', 1, 'j1');
    expect(await store.releaseReservation('c1', 'other', 'USED_UP')).toBeNull();
    expect(await store.releaseReservation('c1', 'j1', 'USED_UP')).toBe('USED_UP');
    expect(await ctx.redis.zcard(h.k.active)).toBe(0);
    expect(await store.getEntry('c1')).toMatchObject({ status: 'USED_UP', seq: 1, jti: null, admJwt: null });
    await called('c2', 1);
    await store.redeem('c2', 1, 'j2');
    await store.commitAdmission('c2', 'j2', 'jwt');
    expect(await store.releaseReservation('c2', 'j2', 'REVOKED')).toBeNull(); // committed: untouched
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['j2']);
  });

  it('S1: releaseReservation never turns REVOKED into USED_UP; it returns the status it applied', async () => {
    await called('c1', 1);
    await store.redeem('c1', 1, 'j1');
    await ctx.redis.hset(h.k.entry('c1'), 'status', 'REVOKED'); // revoked while the reservation was open
    expect(await store.releaseReservation('c1', 'j1', 'USED_UP')).toBe('REVOKED');
    expect(await ctx.redis.zcard(h.k.active)).toBe(0);
    expect(await store.getEntry('c1')).toMatchObject({ status: 'REVOKED', jti: null, admJwt: null });
  });
});
