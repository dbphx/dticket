import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { helpers, seqOf, startCtx, stopCtx, type Ctx, type Helpers } from './helpers.js';
import type { WrStore } from '../../src/redis/store.js';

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

describe('leave (§7.5)', () => {
  it('WAITING → ABANDONED, keeps seq, counts abandons; seq is never handed back', async () => {
    const a = await store.join('c1', null);
    const [sec] = await ctx.redis.time();
    await store.leave('c1');
    expect(await store.getEntry('c1')).toMatchObject({ seq: seqOf(a), status: 'ABANDONED' });
    const s = Number(sec);
    expect((await store.statsWindow(s - 2, s + 2)).abandons).toBe(1);
    expect(await store.redeem('c1', seqOf(a), 'j')).toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    const b = await store.join('c1', seqOf(a));
    expect(b.kind).toBe('NEW');
    expect(seqOf(b)).toBeGreaterThan(seqOf(a));
  });

  it('PRE → ABANDONED and SREM pre', async () => {
    await h.patchCfg({ state: 'PREQUEUE' });
    await store.join('c1', null);
    await store.join('c2', null);
    await store.leave('c1');
    expect(await ctx.redis.smembers(h.k.pre)).toEqual(['c2']);
    expect(await store.getEntry('c1')).toMatchObject({ seq: null, status: 'ABANDONED' });
    // rejoin during the pre-queue goes back into the pre set
    expect(await store.join('c1', null)).toMatchObject({ kind: 'NEW', entry: { status: 'PRE' } });
    expect(await ctx.redis.sismember(h.k.pre, 'c1')).toBe(1);
  });

  it('is a no-op for missing, REVOKED, ADMITTED and already-final entries', async () => {
    await store.leave('ghost');
    expect(await ctx.redis.exists(h.k.entry('ghost'))).toBe(0);
    const exp = Date.now() + 60_000;
    await h.putEntry('r', { seq: 1, status: 'REVOKED' });
    await h.putEntry('a', { seq: 2, status: 'ADMITTED', jti: 'j', admExp: exp, admJwt: 'jwt' });
    await h.putEntry('x', { seq: 3, status: 'EXPIRED' });
    for (const cid of ['r', 'a', 'x']) await store.leave(cid);
    expect((await store.getEntry('r'))?.status).toBe('REVOKED');
    expect((await store.getEntry('a'))?.status).toBe('ADMITTED');
    expect((await store.getEntry('x'))?.status).toBe('EXPIRED');
    const [sec] = await ctx.redis.time();
    const s = Number(sec);
    expect((await store.statsWindow(s - 2, s + 2)).abandons).toBe(0);
  });
});
