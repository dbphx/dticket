import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { helpers, seqOf, startCtx, stopCtx, type Ctx, type Helpers } from './helpers.js';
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

describe('join (§7.2 step 5)', () => {
  it('W3: 1000 concurrent joins for same cid yield one seq', async () => {
    await setCfg({ state: 'ACTIVE' });
    const r = await Promise.all(Array.from({ length: 1000 }, () => store.join('c1', null)));
    expect(new Set(r.map((x) => (x as any).entry.seq)).size).toBe(1);
    expect(r.filter((x) => x.kind === 'NEW')).toHaveLength(1);
    expect(await ctx.redis.get(h.k.issued)).toBe('1');
  });

  it('W4a: leave then join with old ticket → new, larger seq', async () => {
    const a = await store.join('c1', null);
    await store.join('c2', null);
    await store.leave('c1');
    const b = await store.join('c1', seqOf(a));
    expect(b.kind).toBe('NEW');
    expect(seqOf(b)).toBeGreaterThan(seqOf(a));
  });

  it('W4b: revoked cid cannot rejoin', async () => {
    await store.join('c1', null);
    await h.revokeCid('c1');
    expect(await store.join('c1', 1)).toEqual({ kind: 'REVOKED' });
    expect(await store.join('c1', null)).toEqual({ kind: 'REVOKED' });
    // status REVOKED without the rvc key is also final
    await h.putEntry('c2', { seq: 9, status: 'REVOKED' });
    expect(await store.join('c2', 9)).toEqual({ kind: 'REVOKED' });
    expect(await ctx.redis.get(h.k.issued)).toBe('1');
  });

  it('rvc key + missing entry + ticketSeq → REVOKED (branch 1 beats branch 4)', async () => {
    await h.revokeCid('c9');
    expect(await ctx.redis.exists(h.k.entry('c9'))).toBe(0);
    expect(await store.join('c9', 42)).toEqual({ kind: 'REVOKED' });
    expect(await ctx.redis.exists(h.k.entry('c9'))).toBe(0);
  });

  it('revokeCustomer (non-leader Lua): rvc 24 h, entry REVOKED, own jti out of active, rv:{jti} for its lifetime', async () => {
    const now = Date.now();
    await h.putEntry('c1', { seq: 3, status: 'ADMITTED', jti: 'j1', admExp: now + 300_000, admJwt: 'x' });
    await ctx.redis.zadd(h.k.active, now + 300_000, 'j1', now + 300_000, 'j-other');
    await ctx.redis.sadd(h.k.pre, 'c1');
    await store.revokeCustomer('c1', [{ jti: 'j-pg', ttlMs: 120_000 }]);
    expect((await store.getEntry('c1'))?.status).toBe('REVOKED');
    expect(await ctx.redis.pttl(h.k.rvCid('c1'))).toBeGreaterThan(86_000_000);
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['j-other']);
    const ttl1 = await ctx.redis.pttl(h.k.rvJti('j1'));
    expect(ttl1).toBeGreaterThan(290_000);
    expect(ttl1).toBeLessThanOrEqual(301_000); // admExp is host time, the Lua uses Redis TIME (small skew)
    expect(await ctx.redis.pttl(h.k.rvJti('j-pg'))).toBeGreaterThan(110_000);
    expect(await ctx.redis.sismember(h.k.pre, 'c1')).toBe(0);
    // no entry: still rvc, nothing else created
    await store.revokeCustomer('c2', []);
    expect(await ctx.redis.exists(h.k.entry('c2'))).toBe(0);
    expect(await store.join('c2', null)).toEqual({ kind: 'REVOKED' });
  });

  it('releaseActive (non-leader Lua): ZREM only when e:{cid}.jti matches', async () => {
    const now = Date.now();
    await h.putEntry('c1', { seq: 3, status: 'ADMITTED', jti: 'j1', admExp: now + 300_000, admJwt: 'x' });
    await ctx.redis.zadd(h.k.active, now + 300_000, 'j1', now + 300_000, 'j2');
    expect(await store.releaseActive('c1', 'j2')).toBe(false);
    expect(await store.releaseActive('c1', 'j1')).toBe(true);
    expect(await ctx.redis.zrange(h.k.active, 0, -1)).toEqual(['j2']);
    expect((await store.getEntry('c1'))?.status).toBe('ADMITTED');
  });

  it('W4c: expired user rejoins and can redeem new ticket (firstTryAt cleared)', async () => {
    const a = await store.join('c1', null);
    expect(seqOf(a)).toBe(1);
    await h.setServing(1);
    await h.addPassed(0, 1);
    // never tried; 800 s of active time since being called > redeemWindow 600 s
    await h.setActiveClock(800_000);
    expect(await store.redeem('c1', 1, 'j1')).toMatchObject({ kind: 'ERROR', code: 'WR_TICKET_EXPIRED' });
    expect((await store.getEntry('c1'))?.status).toBe('EXPIRED');

    const b = await store.join('c1', 1);
    expect(b.kind).toBe('NEW');
    expect(seqOf(b)).toBe(2);
    const e = (b as any).entry;
    expect(e).toMatchObject({ status: 'WAITING', firstTryAt: null, jti: null, admExp: null, admJwt: null, holdsUsed: 0 });

    await h.setServing(2);
    await h.addPassed(800_000, 2);
    expect(await store.redeem('c1', 2, 'j2')).toMatchObject({ kind: 'RESERVED', jti: 'j2' });
  });

  it('join in PREQUEUE → PRE with seq null, SADD pre', async () => {
    await setCfg({ state: 'PREQUEUE' });
    const r = await store.join('c1', null);
    expect(r.kind).toBe('NEW');
    expect((r as any).entry).toMatchObject({ seq: null, status: 'PRE' });
    expect(await ctx.redis.sismember(h.k.pre, 'c1')).toBe(1);
    expect(await ctx.redis.get(h.k.issued)).toBeNull();
    // reload while still in the pre-queue returns the same record
    expect(await store.join('c1', null)).toMatchObject({ kind: 'EXISTING', entry: { seq: null, status: 'PRE' } });
  });

  it('join when e missing and ticketSeq given → NEED_PG_RESTORE', async () => {
    expect(await store.join('c1', 5)).toEqual({ kind: 'NEED_PG_RESTORE' });
    expect(await ctx.redis.exists(h.k.entry('c1'))).toBe(0);
    await store.restoreEntry('c1', {
      seq: 5, status: 'WAITING', firstTryAt: null, jti: null, admExp: null, admJwt: null, holdsUsed: 0,
    });
    expect(await store.join('c1', 5)).toMatchObject({ kind: 'EXISTING', entry: { seq: 5, status: 'WAITING' } });
    expect(await ctx.redis.ttl(h.k.entry('c1'))).toBeGreaterThan(86_000);
  });

  it('restoreEntry never clobbers a record created meanwhile; restored PRE rejoins the pre set', async () => {
    const fresh = await store.join('c1', null);
    await store.restoreEntry('c1', {
      seq: 99, status: 'WAITING', firstTryAt: null, jti: null, admExp: null, admJwt: null, holdsUsed: 0,
    });
    expect(await store.getEntry('c1')).toEqual((fresh as any).entry);

    await h.patchCfg({ state: 'PREQUEUE' });
    await store.restoreEntry('p1', {
      seq: null, status: 'PRE', firstTryAt: null, jti: null, admExp: null, admJwt: null, holdsUsed: 0,
    });
    expect(await ctx.redis.sismember(h.k.pre, 'p1')).toBe(1);
  });

  it('join returns CEILING_REACHED when issued >= ceiling', async () => {
    await setCfg({ state: 'ACTIVE' }, 2);
    expect(seqOf(await store.join('a', null))).toBe(1);
    expect(seqOf(await store.join('b', null))).toBe(2);
    expect(await store.join('c', null)).toEqual({ kind: 'CEILING_REACHED' });
    expect(await ctx.redis.get(h.k.issued)).toBe('2');
    expect(await ctx.redis.exists(h.k.entry('c'))).toBe(0);
    // missing ceiling fails closed
    await ctx.redis.del(h.k.ceiling);
    expect(await store.join('d', null)).toEqual({ kind: 'CEILING_REACHED' });
  });

  it('existing PRE/WAITING entry is returned unchanged (branch 3)', async () => {
    const a = await store.join('c1', null);
    const b = await store.join('c1', 999);
    expect(b).toEqual({ kind: 'EXISTING', entry: (a as any).entry });
  });

  it('ADMITTED with live admission returns it (branch 2); expired admission → new seq', async () => {
    const exp = Date.now() + 600_000;
    await h.putEntry('c1', { seq: 3, status: 'ADMITTED', jti: 'j', admExp: exp, admJwt: 'jwt' });
    expect(await store.join('c1', 3)).toEqual({
      kind: 'ADMITTED',
      entry: { seq: 3, status: 'ADMITTED', firstTryAt: null, jti: 'j', admExp: exp, admJwt: 'jwt', holdsUsed: 0 },
    });
    await h.putEntry('c2', { seq: 4, status: 'ADMITTED', jti: 'k', admExp: Date.now() - 60_000, admJwt: 'jwt' });
    const r = await store.join('c2', 4);
    expect(r).toMatchObject({ kind: 'NEW', entry: { seq: 1, status: 'WAITING', jti: null } });
  });

  it('USED_UP / ABANDONED / EXPIRED rejoin get a new seq at the end', async () => {
    await h.setIssued(10);
    for (const [cid, status] of [['u', 'USED_UP'], ['a', 'ABANDONED'], ['x', 'EXPIRED']] as const) {
      await h.putEntry(cid, { seq: 1, status, firstTryAt: 5, holdsUsed: 3 });
    }
    const seqs = [];
    for (const cid of ['u', 'a', 'x']) {
      const r = await store.join(cid, 1);
      expect(r).toMatchObject({ kind: 'NEW', entry: { status: 'WAITING', firstTryAt: null, holdsUsed: 0 } });
      seqs.push(seqOf(r));
    }
    expect(seqs).toEqual([11, 12, 13]);
  });

  it('state outcomes: OFF, DRAINING, RECOVERING, and missing cfg → RECOVERING', async () => {
    for (const state of ['OFF', 'DRAINING', 'RECOVERING'] as const) {
      await h.patchCfg({ state });
      expect(await store.join('c1', null)).toEqual({ kind: 'STATE', state });
    }
    await ctx.redis.del(h.k.cfg);
    expect(await store.join('c1', null)).toEqual({ kind: 'STATE', state: 'RECOVERING' });
    expect(await store.readCfg()).toBeNull();
    expect(await ctx.redis.exists(h.k.entry('c1'))).toBe(0);
  });

  it('OPENING and PAUSED issue seqs; PREQUEUE does not', async () => {
    await h.patchCfg({ state: 'OPENING' });
    expect(seqOf(await store.join('a', null))).toBe(1);
    await h.patchCfg({ state: 'PAUSED', hardPause: true });
    expect(seqOf(await store.join('b', null))).toBe(2);
  });
});
