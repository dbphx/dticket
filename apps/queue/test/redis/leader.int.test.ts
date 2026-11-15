import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { defaultCfg, helpers, seqOf, startCtx, stopCtx, type Ctx, type Helpers } from './helpers.js';
import { NotLeaderError, type WrStore } from '../../src/redis/store.js';

let ctx: Ctx;
let h: Helpers;
let store: WrStore;

beforeAll(async () => {
  ctx = await startCtx();
  h = helpers(ctx.redis);
  store = ctx.store;
}, 120_000);
afterAll(() => stopCtx(ctx));
beforeEach(async () => {
  await ctx.redis.flushdb();
  await h.setCfg({ state: 'ACTIVE' });
});

describe('leader lock', () => {
  it('leader: only holder can renew; advance with wrong leaderId is rejected', async () => {
    expect(await store.acquireLeader('A', 5_000)).toBe(true);
    expect(await store.acquireLeader('B', 5_000)).toBe(false);
    expect(await store.renewLeader('B', 5_000)).toBe(false);
    expect(await store.renewLeader('A', 8_000)).toBe(true);
    const pttl = await ctx.redis.pttl(h.k.leader);
    expect(pttl).toBeGreaterThan(5_000);
    expect(await ctx.redis.get(h.k.leader)).toBe('A');

    await h.setIssued(100);
    await expect(store.advance('B', 10, 1_000, true)).rejects.toBeInstanceOf(NotLeaderError);
    await expect(store.sealPrequeue('B')).rejects.toBeInstanceOf(NotLeaderError);
    expect(await store.writeCfg(defaultCfg({ rate: 1 }), 'B')).toBe(false);
    expect(await ctx.redis.get(h.k.serving)).toBeNull();
    expect(await ctx.redis.get(h.k.activeClock)).toBeNull();
    expect((await store.readCfg())?.rate).toBe(70);

    expect(await store.advance('A', 10, 1_000, true)).toEqual({ serving: 10, activeClock: 1_000 });
  });

  it('lock expires and can then be taken by another instance', async () => {
    expect(await store.acquireLeader('A', 50)).toBe(true);
    await new Promise((r) => setTimeout(r, 120));
    expect(await store.renewLeader('A', 5_000)).toBe(false);
    expect(await store.acquireLeader('B', 5_000)).toBe(true);
    expect(await store.renewLeader('A', 5_000)).toBe(false);
  });
});

describe('cfg', () => {
  it('writeCfg (leader-gated) and readCfg round-trip every field', async () => {
    await ctx.redis.del(h.k.cfg);
    expect(await store.readCfg()).toBeNull();
    await store.acquireLeader('A', 5_000);
    const cfg = defaultCfg({
      state: 'PAUSED', hardPause: true, brakeFactor: 0.49, requirePhoneVerified: false,
      turnstileMode: 'strict', messageVi: 'Hạng GA đã hết vé.', messageEn: 'GA is sold out.',
      closesAt: 1_763_650_000_000, version: 12, gen: 3,
    });
    expect(await store.writeCfg(cfg, 'A')).toBe(true);
    expect(await store.readCfg()).toEqual(cfg);
    expect(await store.writeCfg(defaultCfg(), 'A')).toBe(true);
    expect(await store.readCfg()).toEqual(defaultCfg());
  });
});

describe('advance', () => {
  beforeEach(async () => {
    await store.acquireLeader('L', 10_000);
  });

  it('clamps N to issued, counts called, records passed with activeClock member', async () => {
    await h.setIssued(25);
    const [sec] = await ctx.redis.time();
    expect(await store.advance('L', 10, 1_000, true)).toEqual({ serving: 10, activeClock: 1_000 });
    expect(await store.advance('L', 10, 1_000, false)).toEqual({ serving: 20, activeClock: 1_000 });
    expect(await store.advance('L', 10, 1_000, true)).toEqual({ serving: 25, activeClock: 2_000 });
    expect(await store.advance('L', 10, 1_000, true)).toEqual({ serving: 25, activeClock: 3_000 });
    const passed = await ctx.redis.zrange(h.k.passed, 0, -1, 'WITHSCORES');
    expect(passed.map((x, i) => (i % 2 ? Number(x) : x))).toEqual([
      // member format: zero-padded activeClock ms so equal-N ties sort by time
      '0000000000001000', 20, '0000000000002000', 25, '0000000000003000', 25,
    ]);
    const s = Number(sec);
    expect((await store.statsWindow(s - 2, s + 2)).called).toBe(25);
  });

  it('trims passed to the last 7200 ticks', async () => {
    await h.setIssued(1_000_000);
    await Promise.all(Array.from({ length: 7300 }, () => store.advance('L', 1, 1_000, true)));
    expect(await ctx.redis.zcard(h.k.passed)).toBe(7200);
    expect(await ctx.redis.zrange(h.k.passed, 0, 0, 'WITHSCORES')).toEqual(['0000000000101000', '101']);
  }, 30_000);
});

describe('sealPrequeue (§6.2 step 1)', () => {
  beforeEach(async () => {
    await store.acquireLeader('L', 10_000);
    await h.patchCfg({ state: 'PREQUEUE' });
  });

  it('atomically sets OPENING, reserves a block of seqs and snapshots pre; idempotent', async () => {
    await h.setIssued(5);
    for (const c of ['a', 'b', 'c']) await store.join(c, null);
    expect(await store.sealPrequeue('L')).toEqual({ base: 5, size: 3 });
    expect((await store.readCfg())?.state).toBe('OPENING');
    expect(await ctx.redis.get(h.k.issued)).toBe('8');
    expect(await ctx.redis.exists(h.k.pre)).toBe(0);
    expect((await ctx.redis.smembers(h.k.preSnap)).sort()).toEqual(['a', 'b', 'c']);
    // newcomers get numbers after the whole pre-queue block
    expect(seqOf(await store.join('d', null))).toBe(9);
    // re-run after a crash: nothing changes
    expect(await store.sealPrequeue('L')).toBeNull();
    expect(await ctx.redis.get(h.k.issued)).toBe('9');
    // pre-queue members reloading still see their PRE record
    expect(await store.join('a', null)).toMatchObject({ kind: 'EXISTING', entry: { status: 'PRE', seq: null } });
  });

  it('empty pre-queue: {base, size: 0}, no rename', async () => {
    await h.setIssued(7);
    expect(await store.sealPrequeue('L')).toEqual({ base: 7, size: 0 });
    expect(await ctx.redis.exists(h.k.preSnap)).toBe(0);
    expect((await store.readCfg())?.state).toBe('OPENING');
    expect(await ctx.redis.get(h.k.issued)).toBe('7');
  });

  it('refuses to move a running queue back to OPENING', async () => {
    await h.patchCfg({ state: 'ACTIVE' });
    await expect(store.sealPrequeue('L')).rejects.toThrow(/state/i);
    expect((await store.readCfg())?.state).toBe('ACTIVE');
  });
});

describe('statsWindow', () => {
  it('sums every field across stats:{sec} keys in [from, to]', async () => {
    await ctx.redis.hset(h.k.stats(100), { joins: '2', called: '5', redeems: '1' });
    await ctx.redis.hset(h.k.stats(101), { joins: '3', hold429: '4' });
    await ctx.redis.hset(h.k.stats(102), { joins: '100' });
    expect(await store.statsWindow(100, 101)).toEqual({
      joins: 5, called: 5, redeems: 1, redeem429: 0, abandons: 0, holds: 0, hold429: 4,
    });
  });

  it('join counts joins for new entries only', async () => {
    const [sec] = await ctx.redis.time();
    await store.join('c1', null);
    await store.join('c1', null);
    await store.join('c2', null);
    const s = Number(sec);
    expect((await store.statsWindow(s - 2, s + 2)).joins).toBe(2);
  });
});
