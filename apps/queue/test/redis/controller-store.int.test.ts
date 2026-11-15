// WrStore methods added for the controller (Task 7): counters, pruneActive, setCeiling,
// writeStatus, readEntryHoldsUsed, bootExists. Every write is leader-gated inside Lua (§9.2).
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { defaultCfg, helpers, startCtx, stopCtx, type Ctx, type Helpers } from './helpers.js';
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
  await h.setCfg({ state: 'ACTIVE' }, 500);
  await store.acquireLeader('L', 10_000);
});

const redisNow = async () => {
  const [s, us] = await ctx.redis.time();
  return Number(s) * 1000 + Math.floor(Number(us) / 1000);
};

describe('counters', () => {
  it('returns issued/serving/ceiling/activeClock and counts only live active members', async () => {
    expect(await store.counters()).toEqual({ issued: 0, serving: 0, ceiling: 500, activeClock: 0, activeCount: 0 });
    await h.setIssued(42);
    await h.setServing(17);
    await h.setActiveClock(9_000);
    const now = await redisNow();
    await ctx.redis.zadd(h.k.active, now - 1_000, 'expired', now + 60_000, 'live1', now + 120_000, 'live2');
    expect(await store.counters()).toEqual({ issued: 42, serving: 17, ceiling: 500, activeClock: 9_000, activeCount: 2 });
  });
});

describe('pruneActive', () => {
  it('removes expired members for the leader only', async () => {
    const now = await redisNow();
    await ctx.redis.zadd(h.k.active, now - 1_000, 'old', now + 60_000, 'live');
    await expect(store.pruneActive('X')).rejects.toBeInstanceOf(NotLeaderError);
    expect(await ctx.redis.zcard(h.k.active)).toBe(2);
    expect(await store.pruneActive('L')).toBe(1);
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['live']);
  });
});

describe('setCeiling', () => {
  it('only raises, only for the leader', async () => {
    await expect(store.setCeiling('X', 9_000)).rejects.toBeInstanceOf(NotLeaderError);
    expect(await ctx.redis.get(h.k.ceiling)).toBe('500');
    expect(await store.setCeiling('L', 50_500)).toBe(50_500);
    expect(await store.setCeiling('L', 100)).toBe(50_500);
    expect(await ctx.redis.get(h.k.ceiling)).toBe('50500');
    await ctx.redis.del(h.k.ceiling);
    expect(await store.setCeiling('L', 7)).toBe(7);
  });
});

describe('writeStatus', () => {
  it('stores the JSON for the leader only', async () => {
    expect(await store.writeStatus('X', '{"a":1}')).toBe(false);
    expect(await ctx.redis.get(h.k.status)).toBeNull();
    expect(await store.writeStatus('L', '{"a":2}')).toBe(true);
    expect(await ctx.redis.get(h.k.status)).toBe('{"a":2}');
    expect(await store.readStatus()).toBe('{"a":2}');
  });
});

describe('readEntryHoldsUsed', () => {
  it('returns jti + holdsUsed per cid in order, null for missing entries', async () => {
    await h.putEntry('a', { status: 'ADMITTED', jti: 'j-a', holdsUsed: 3 });
    await h.putEntry('b', { status: 'ADMITTED', jti: 'j-b', holdsUsed: 0 });
    expect(await store.readEntryHoldsUsed(['b', 'missing', 'a'])).toEqual([
      { jti: 'j-b', holdsUsed: 0 }, null, { jti: 'j-a', holdsUsed: 3 },
    ]);
    expect(await store.readEntryHoldsUsed([])).toEqual([]);
  });
});

describe('bootExists', () => {
  it('reflects the boot key', async () => {
    expect(await store.bootExists()).toBe(false);
    await ctx.redis.set(h.k.boot, 'x');
    expect(await store.bootExists()).toBe(true);
  });
});

describe('cfg autoBrake', () => {
  it('round-trips and defaults to true when the field is absent', async () => {
    expect(await store.writeCfg(defaultCfg({ autoBrake: false }), 'L')).toBe(true);
    expect((await store.readCfg())?.autoBrake).toBe(false);
    await ctx.redis.hdel(h.k.cfg, 'autoBrake');
    expect((await store.readCfg())?.autoBrake).toBe(true);
  });
});

describe('patchCfg (field-scoped, never state/gen/epoch)', () => {
  it('HSETs only the given fields, leader-gated', async () => {
    await h.patchCfg({ state: 'OPENING', gen: 4 });
    expect(await store.patchCfg('L', { brakeFactor: 0.3, hardPause: true, messageVi: null, closesAt: 123 })).toBe(true);
    expect(await store.readCfg()).toEqual(defaultCfg({ state: 'OPENING', gen: 4, brakeFactor: 0.3, hardPause: true, closesAt: 123 }));
    expect(await store.patchCfg('X', { brakeFactor: 0.9 })).toBe(false);
    expect((await store.readCfg())?.brakeFactor).toBe(0.3);
    expect(await store.patchCfg('L', {})).toBe(true);
  });

  it('rejects state, gen and epoch (type level and at runtime)', async () => {
    // @ts-expect-error state is not patchable
    await expect(store.patchCfg('L', { state: 'ACTIVE' })).rejects.toThrow(/state/);
    // @ts-expect-error gen is not patchable
    await expect(store.patchCfg('L', { gen: 9 })).rejects.toThrow(/gen/);
    // @ts-expect-error epoch is not patchable
    await expect(store.patchCfg('L', { epoch: 9 })).rejects.toThrow(/epoch/);
    expect((await store.readCfg())?.state).toBe('ACTIVE');
  });

  it('does not create a partial cfg when cfg is missing', async () => {
    await ctx.redis.del(h.k.cfg);
    expect(await store.patchCfg('L', { brakeFactor: 0.5 })).toBe(false);
    expect(await ctx.redis.exists(h.k.cfg)).toBe(0);
  });
});

describe('transition (CAS on from-state)', () => {
  it('moves state only when the current state equals from; applies extra fields', async () => {
    expect(await store.transition('L', 'PREQUEUE', 'OPENING')).toBe(false);
    expect((await store.readCfg())?.state).toBe('ACTIVE');
    expect(await store.transition('L', 'ACTIVE', 'DRAINING', { hardPause: true })).toBe(true);
    expect(await store.readCfg()).toEqual(defaultCfg({ state: 'DRAINING', hardPause: true }));
  });

  it('throws NotLeaderError for a non-leader and leaves state alone', async () => {
    await expect(store.transition('X', 'ACTIVE', 'DRAINING')).rejects.toBeInstanceOf(NotLeaderError);
    expect((await store.readCfg())?.state).toBe('ACTIVE');
  });

  it('fails when cfg is missing', async () => {
    await ctx.redis.del(h.k.cfg);
    expect(await store.transition('L', 'ACTIVE', 'DRAINING')).toBe(false);
    expect(await ctx.redis.exists(h.k.cfg)).toBe(0);
  });
});
