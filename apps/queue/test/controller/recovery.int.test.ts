// Spec 06 §9.1: recovery after Redis data loss or failover (W11, W12, Review#2).
import { randomUUID } from 'node:crypto';
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { RedisEventSink } from '../../src/adapters/redis-events.js';
import { WrOpeningJob } from '../../src/controller/opening.js';
import { EntryRestorer, WrRecoveryJob } from '../../src/controller/recovery.js';
import { cfgToHash } from '../../src/redis/store.js';
import type { TicketRow } from '../../src/pg/types.js';
import { defaultCfg, seqOf } from '../redis/helpers.js';
import { T0, insertSession, makeController, reset, startEnv, stopEnv, type Env } from './helpers.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(async () => {
  vi.restoreAllMocks();
  await reset(e);
});

const L = 'ctl-A';
const STAFF = randomUUID();
const ctx = (signal = new AbortController().signal) => ({ leaderId: L, signal });

function jobs() {
  const sink = new RedisEventSink();
  const opening = new WrOpeningJob({ store: e.r.store, repo: e.repo });
  const recovery = new WrRecoveryJob({ store: e.r.store, repo: e.repo, opening, sink });
  return { sink, opening, recovery };
}

async function seedRedis(sid: string, state: 'PREQUEUE' | 'ACTIVE', gen = 3) {
  await e.r.redis.hset(e.h.k.cfg, cfgToHash(defaultCfg({ state, sessionId: sid, gen })));
  await e.r.store.acquireLeader(L, 60_000);
}

/** The 1 s ticket writer, done by hand: copy every e:{cid} into waiting_room_ticket. */
async function writeTickets(sid: string, cids: string[], at = new Date(Date.now() - 1_000)) {
  const rows: TicketRow[] = [];
  for (const c of cids) {
    const en = (await e.r.store.getEntry(c))!;
    rows.push({ customerId: c, seq: en.seq, status: en.status, firstTryAtClock: en.firstTryAt,
      joinedAt: at, updatedAt: at, clientIp: '10.0.0.1', deviceHash: 'dev' });
  }
  await e.repo.upsertTicketsSync(sid, rows);
}

/** A full redeem as the HTTP layer does it: Lua reserve, PG insert, commit the JWT. */
async function admit(sid: string, cid: string, seq: number): Promise<{ jti: string; jwt: string }> {
  const jti = randomUUID();
  const r = await e.r.store.redeem(cid, seq, jti);
  if (r.kind !== 'RESERVED') throw new Error(`redeem: ${JSON.stringify(r)}`);
  const jwt = `jwt-${seq}-${jti}`;
  await e.repo.insertAdmission({
    jti, sessionId: sid, customerId: cid, seq, kid: 'k1', token: jwt, redeemedAt: new Date(),
    expiresAt: new Date(r.exp), holdsUsed: 2, releasedAt: null, revokedAt: null,
  });
  await e.r.store.commitAdmission(cid, jti, jwt);
  return { jti, jwt };
}

const flushAll = async () => {
  await e.r.redis.flushall();
  await e.r.store.acquireLeader(L, 60_000);
};

const uuids = (n: number) => Array.from({ length: n }, () => randomUUID());

describe('needed() (§9.1 detection)', () => {
  it('false without a live session, even with boot missing', async () => {
    await e.r.redis.del(e.h.k.boot);
    expect(await jobs().recovery.needed()).toBe(false);
  });

  it('boot missing / issued regressed / failover event / stuck in RECOVERING', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await seedRedis(sid, 'ACTIVE');
    await e.h.setIssued(100);
    const { recovery, sink } = jobs();
    expect(await recovery.needed()).toBe(false);

    await e.r.redis.del(e.h.k.boot);
    expect(await recovery.needed()).toBe(true);
    await e.r.redis.set(e.h.k.boot, 'b');

    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 5_000, serving: 50, issued: 120 });
    expect(await recovery.needed()).toBe(true);
    await e.h.setIssued(120);
    expect(await recovery.needed()).toBe(false);

    sink.onEvent({ type: 'FAILOVER', at: Date.now() });
    expect(await recovery.needed()).toBe(true);
    await recovery.run('FAILOVER_EVENT', ctx());
    expect(await recovery.needed()).toBe(false);

    await e.h.patchCfg({ state: 'RECOVERING' }); // a previous run was aborted
    expect(await recovery.needed()).toBe(true);
  });
});

describe('W11: FLUSHALL → recovery', () => {
  it('ACTIVE: nobody loses seq; new seqs > all old; no duplicate admission; revoked stays revoked; redeemWindow correct', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await seedRedis(sid, 'ACTIVE', 3);
    await e.repo.raiseCeiling(sid, 50_030);
    await e.h.setCeiling(50_030);
    const cids = uuids(30);
    for (const c of cids) await e.r.store.join(c, null); // seqs 1..30
    const seqs = new Map(cids.map((c, i) => [c, i + 1]));
    // N reached 5 at activeClock 1 s, then 20 at 650 s; now 700 s
    await e.h.setServing(20);
    await e.h.setActiveClock(700_000);
    await e.h.addPassed(1_000, 5);
    await e.h.addPassed(650_000, 20);
    for (const [clock, serving] of [[1_000, 5], [650_000, 20], [700_000, 20]] as const) {
      await e.repo.appendServingLog({ sessionId: sid, activeClockMs: clock, serving, issued: 30 });
    }
    const admitted = cids[5]!; // seq 6
    const { jwt, jti } = await admit(sid, admitted, 6);
    const revoked = cids[6]!; // seq 7
    await e.repo.revoke(sid, [revoked], 'bot', STAFF);
    await e.h.revokeCid(revoked);
    await writeTickets(sid, cids);

    await flushAll();
    const { recovery } = jobs();
    expect(await recovery.needed()).toBe(true);
    await recovery.run('BOOT_MISSING', ctx());

    const cfg = (await e.r.store.readCfg())!;
    expect(cfg).toMatchObject({ state: 'ACTIVE', sessionId: sid });
    // cfg was lost: gen restarts from the clock (seconds), so it is new to every client
    expect(cfg.gen).toBeGreaterThan(Math.floor(Date.now() / 1000) - 60);
    expect((await e.repo.liveSession())!.state).toBe('ACTIVE'); // RECOVERING never reached PG
    expect(await e.r.redis.exists(e.h.k.boot)).toBe(1);
    expect(await recovery.needed()).toBe(false);
    expect(await e.r.redis.get(e.h.k.serving)).toBe('20');
    expect(await e.r.redis.get(e.h.k.activeClock)).toBe('700000');
    expect(await e.r.redis.zrange(e.h.k.passed, 0, -1, 'WITHSCORES'))
      .toEqual(['0000000000001000', '5', '0000000000650000', '20', '0000000000700000', '20']);
    expect(await e.r.redis.get(e.h.k.issued)).toBe('50030');
    expect(Number(await e.r.redis.get(e.h.k.ceiling))).toBe(100_030);
    expect((await e.repo.liveSession())!.issuedCeiling).toBe(100_030);
    expect(await e.r.store.readGaps()).toEqual([{ from: 31, to: 50_030 }]);

    // nobody loses their number
    for (const c of cids) {
      if (c === revoked) continue;
      expect((await e.r.store.getEntry(c))!.seq).toBe(seqs.get(c));
    }
    // reload / other device: same record
    expect(await e.r.store.join(cids[20]!, null)).toMatchObject({ kind: 'EXISTING', entry: { seq: 21 } });
    // newcomers above everything handed out before
    expect(seqOf(await e.r.store.join(randomUUID(), null))).toBe(50_031);
    // admission not issued twice
    expect(await e.r.store.redeem(admitted, 6, randomUUID())).toEqual({ kind: 'ADMITTED_EXISTING', admJwt: jwt });
    expect(await e.r.redis.zscore(e.h.k.active, jti)).not.toBeNull();
    expect((await e.r.store.getEntry(admitted))!.holdsUsed).toBe(2);
    // revoked stays revoked
    expect(await e.r.store.join(revoked, 7)).toEqual({ kind: 'REVOKED' });
    expect(await e.r.store.redeem(revoked, 7, randomUUID())).toMatchObject({ kind: 'ERROR', code: 'WR_REVOKED' });
    // passed restored → the window is measured from the real call time
    expect(await e.r.store.redeem(cids[1]!, 2, randomUUID())).toMatchObject({ kind: 'ERROR', code: 'WR_TICKET_EXPIRED' });
    expect(await e.r.store.redeem(cids[14]!, 15, randomUUID())).toMatchObject({ kind: 'RESERVED' });

    const status = JSON.parse((await e.r.store.readStatus())!);
    expect(status).toMatchObject({ state: 'ACTIVE', serving: 20, gen: cfg.gen });
    const audit = (await e.pg.pool.query(`SELECT details FROM audit_log WHERE action='WR_RECOVERY'`)).rows;
    expect(audit).toHaveLength(1);
    expect(audit[0].details).toMatchObject({ reason: 'BOOT_MISSING', restoredEntries: 30, restoredAdmissions: 1 });
  });

  it('PREQUEUE: pre-queue members stay in pre; revoked are kept out; opening then numbers them first', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'PREQUEUE' });
    await seedRedis(sid, 'PREQUEUE');
    await e.repo.raiseCeiling(sid, 50_000);
    await e.h.setCeiling(50_000);
    const pre = uuids(50);
    for (const c of pre) await e.r.store.join(c, null);
    await writeTickets(sid, pre);
    const revoked = pre[0]!;
    await e.repo.revoke(sid, [revoked], 'bot', STAFF);

    await flushAll();
    const { recovery, opening } = jobs();
    expect(await recovery.needed()).toBe(true);
    await recovery.run('BOOT_MISSING', ctx());
    expect((await e.r.store.readCfg())!.state).toBe('PREQUEUE');
    expect((await e.r.redis.smembers(e.h.k.pre)).sort()).toEqual(pre.slice(1).sort());
    expect(await e.r.store.join(pre[3]!, null)).toMatchObject({ kind: 'EXISTING', entry: { status: 'PRE', seq: null } });
    expect(await e.r.store.join(revoked, null)).toEqual({ kind: 'REVOKED' });

    await opening.run(ctx());
    const got = await Promise.all(pre.slice(1).map(async (c) => (await e.r.store.getEntry(c))!.seq!));
    expect(new Set(got).size).toBe(49);
    const late = seqOf(await e.r.store.join(randomUUID(), null));
    expect(late).toBeGreaterThan(Math.max(...got));
    expect(Math.min(...got)).toBeGreaterThan(50_000); // above every number the old Redis could have issued
  });

  it('OPENING: assigned keep their seq, the rest are numbered, no duplicates, newcomers above all', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'PREQUEUE' });
    await seedRedis(sid, 'PREQUEUE');
    await e.r.redis.set(e.h.k.ceiling, '1000000');
    const pre = uuids(6_000);
    for (let i = 0; i < pre.length; i += 1000) await Promise.all(pre.slice(i, i + 1000).map((c) => e.r.store.join(c, null)));
    await writeTickets(sid, pre);
    // a joiner during OPENING (seq after the block), persisted by the writer
    const during = randomUUID();
    const crash = new WrOpeningJob({
      store: e.r.store, repo: e.repo,
      hooks: {
        afterSeal: async () => { await e.r.store.join(during, null); await writeTickets(sid, [during]); },
        afterLot: () => { throw new Error('crash'); },
      },
    });
    await expect(crash.run(ctx())).rejects.toThrow('crash');
    const before = new Map<string, number | null>();
    for (const c of pre) before.set(c, (await e.repo.ticket(sid, c))!.seq);
    const assigned = [...before.entries()].filter(([, s]) => s !== null);
    expect(assigned).toHaveLength(5_000);
    expect((await e.repo.liveSession())!.state).toBe('OPENING');

    await flushAll();
    const { recovery } = jobs();
    await recovery.run('BOOT_MISSING', ctx());

    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    expect((await e.repo.liveSession())!.state).toBe('ACTIVE');
    const after = new Map<string, number>();
    for (const c of pre) after.set(c, (await e.r.store.getEntry(c))!.seq!);
    for (const [c, s] of assigned) expect(after.get(c)).toBe(s);
    const all = [...after.values(), (await e.r.store.getEntry(during))!.seq!];
    expect(all.every((s) => typeof s === 'number')).toBe(true);
    expect(new Set(all).size).toBe(6_001);
    for (const c of pre) expect((await e.repo.ticket(sid, c))!.seq).toBe(after.get(c));
    // the remaining pre-queue customers got the free numbers of their batch: still ahead of OPENING joiners
    const duringSeq = (await e.r.store.getEntry(during))!.seq!;
    const remaining = pre.filter((c) => before.get(c) === null).map((c) => after.get(c)!);
    expect(remaining).toHaveLength(1_000);
    expect(Math.max(...remaining)).toBeLessThan(duringSeq);
    expect([...after.values()].every((s) => s >= 1 && s <= 6_000)).toBe(true);
    const late = seqOf(await e.r.store.join(randomUUID(), null));
    expect(late).toBeGreaterThan(Math.max(...all));
  }, 60_000);

  it('OPENING, no OPENING joiner flushed: resumed seqs stay out of the gap and N walks through them', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'PREQUEUE', opensAt: T0 });
    await seedRedis(sid, 'PREQUEUE');
    await e.repo.raiseCeiling(sid, 1_000_000);
    await e.r.redis.set(e.h.k.ceiling, '1000000');
    const pre = uuids(6_000);
    for (let i = 0; i < pre.length; i += 1000) await Promise.all(pre.slice(i, i + 1000).map((c) => e.r.store.join(c, null)));
    await writeTickets(sid, pre);
    const crash = new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks: { afterLot: () => { throw new Error('crash'); } } });
    await expect(crash.run(ctx())).rejects.toThrow('crash');
    const remaining = new Set<string>();
    for (const c of pre) if ((await e.repo.ticket(sid, c))!.seq === null) remaining.add(c);
    expect(remaining.size).toBe(1_000);

    await flushAll();
    await jobs().recovery.run('BOOT_MISSING', ctx());
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    const seqs = await Promise.all([...remaining].map(async (c) => (await e.r.store.getEntry(c))!.seq!));
    expect(Math.min(...seqs)).toBe(5_001);
    expect(Math.max(...seqs)).toBe(6_000);
    for (const g of await e.r.store.readGaps()) expect(g.from).toBeGreaterThan(6_000);

    // N reaches the end of lot 0; the next ticks call 5001.. normally instead of jumping
    await e.h.setServing(5_000);
    const hn = makeController(e, { t: T0 + 10_000, id: L });
    const r = await hn.c.tickOnce();
    expect(r.serving).toBe(5_088);
    const passed = await e.r.redis.zrangebyscore(e.h.k.passed, 5_001, 6_000, 'WITHSCORES');
    expect(passed[1]).toBe('5088'); // first record past 5000 is one normal step, not the gap's end
  }, 60_000);

  it('interrupted recovery then a rerun keeps both gaps; one tick jumps N over both', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE', opensAt: T0 });
    await seedRedis(sid, 'ACTIVE');
    await e.repo.raiseCeiling(sid, 50_030);
    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 5_000, serving: 30, issued: 30 });
    await flushAll();

    const ac = new AbortController();
    const orig = e.r.store.setCeiling.bind(e.r.store);
    const spy = vi.spyOn(e.r.store, 'setCeiling').mockImplementationOnce(async (l, v) => {
      const r = await orig(l, v);
      ac.abort(); // the leader is lost right after the counters were restored
      return r;
    });
    await jobs().recovery.run('BOOT_MISSING', ctx(ac.signal));
    spy.mockRestore();
    expect((await e.r.store.readCfg())!.state).toBe('RECOVERING');
    expect(await e.r.store.readGaps()).toEqual([{ from: 31, to: 50_030 }]);

    const { recovery } = jobs();
    expect(await recovery.needed()).toBe(true);
    await recovery.run('BOOT_MISSING', ctx());
    expect(await e.r.store.readGaps()).toEqual([{ from: 31, to: 50_030 }, { from: 50_031, to: 100_030 }]);
    expect(await e.r.redis.get(e.h.k.issued)).toBe('100030');

    const hn = makeController(e, { t: T0 + 10_000, id: L });
    const r = await hn.c.tickOnce();
    expect(r).toMatchObject({ state: 'ACTIVE', serving: 100_030 });
    expect(await e.r.store.readGaps()).toEqual([]);
  });
});

describe('W12: failover without key loss', () => {
  it('reconciles; a customer with a fresh admission is not admitted twice; newer Redis state wins', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await seedRedis(sid, 'ACTIVE', 5);
    await e.repo.raiseCeiling(sid, 50_010);
    await e.h.setCeiling(50_010);
    const cids = uuids(10);
    for (const c of cids) await e.r.store.join(c, null);
    await e.h.setServing(10);
    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 1_000, serving: 10, issued: 10 });
    await writeTickets(sid, cids);
    const leaver = cids[9]!;
    await e.r.store.leave(leaver); // in Redis only: the writer has not flushed yet

    const cid = cids[2]!;
    const { jwt, jti } = await admit(sid, cid, 3);
    // the last few hundred ms of writes are lost on the promoted replica
    await e.r.redis.del(e.h.k.entry(cid));
    await e.r.redis.zrem(e.h.k.active, jti);
    const { recovery, sink } = jobs();
    expect(await recovery.needed()).toBe(false); // boot is still there
    sink.onEvent({ type: 'FAILOVER', at: Date.now() });
    expect(await recovery.needed()).toBe(true);
    const genBefore = (await e.r.store.readCfg())!.gen;
    await recovery.run('FAILOVER_EVENT', ctx());

    expect(await recovery.needed()).toBe(false);
    const cfg = (await e.r.store.readCfg())!;
    expect(cfg.state).toBe('ACTIVE');
    expect(cfg.gen).toBe(genBefore + 2); // RECOVERING (+1), back to ACTIVE (+1)
    expect(await e.r.store.redeem(cid, 3, randomUUID())).toEqual({ kind: 'ADMITTED_EXISTING', admJwt: jwt });
    expect(await e.r.redis.zscore(e.h.k.active, jti)).not.toBeNull();
    expect((await e.r.store.getEntry(leaver))!.status).toBe('ABANDONED');
    expect(await e.r.redis.get(e.h.k.issued)).toBe('50010');
    expect(await e.r.store.readGaps()).toEqual([{ from: 11, to: 50_010 }]);
  });
});

describe('EntryRestorer (join branch 4) and Review#2', () => {
  it('restores a matching ticket, refuses a mismatched seq, reports revoked', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await seedRedis(sid, 'ACTIVE');
    await e.h.setCeiling(1_000);
    const [a, b] = uuids(2);
    await e.r.store.join(a!, null);
    await e.r.store.join(b!, null);
    await writeTickets(sid, [a!, b!]);
    await e.r.redis.del(e.h.k.entry(a!), e.h.k.entry(b!));
    await e.repo.revoke(sid, [b!], 'bot', STAFF);
    const r = new EntryRestorer(e.r.store, e.repo);

    expect(await e.r.store.join(a!, 1)).toEqual({ kind: 'NEED_PG_RESTORE' });
    expect(await r.restoreEntryFromPg(sid, a!, 9)).toBeNull();
    expect(await r.restoreEntryFromPg(sid, a!, 1)).toMatchObject({ seq: 1, status: 'WAITING' });
    expect(await e.r.store.join(a!, 1)).toMatchObject({ kind: 'EXISTING', entry: { seq: 1 } });
    expect(await r.restoreEntryFromPg(sid, b!, 2)).toMatchObject({ status: 'REVOKED' });
  });

  it('Review#2: ticket from older epoch is treated as new user (new seq), not restored', async () => {
    const old = await insertSession(e.pg.pool, { state: 'ACTIVE', epoch: 7 });
    await seedRedis(old, 'ACTIVE');
    await e.h.setCeiling(1_000);
    const cid = randomUUID();
    for (let i = 0; i < 5; i++) await e.r.store.join(randomUUID(), null);
    expect(seqOf(await e.r.store.join(cid, null))).toBe(6);
    await writeTickets(old, [cid]);
    await e.pg.pool.query(`UPDATE waiting_room_session SET state='ENDED' WHERE id=$1`, [old]);
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE', epoch: 8 });

    // a new session wipes the previous session's keys (they carry no epoch)
    expect(await e.r.store.resetForSession(L, defaultCfg({ state: 'ACTIVE', sessionId: sid, epoch: 8 }))).toBe(true);
    expect(await e.r.store.getEntry(cid)).toBeNull();
    expect(await e.r.redis.get(e.h.k.leader)).toBe(L);
    expect(await e.r.redis.exists(e.h.k.boot)).toBe(1);
    await e.h.setCeiling(1_000);

    expect(await e.r.store.join(cid, 6)).toEqual({ kind: 'NEED_PG_RESTORE' });
    expect(await new EntryRestorer(e.r.store, e.repo).restoreEntryFromPg(sid, cid, 6)).toBeNull();
    expect(await e.r.store.join(cid, null)).toMatchObject({ kind: 'NEW', entry: { seq: 1, status: 'WAITING' } });
  });

  it('resetForSession removes cfg before scanning, so joins fail closed meanwhile', async () => {
    await seedRedis(randomUUID(), 'ACTIVE');
    const unlink = vi.spyOn(e.r.store, 'unlinkKeys');
    expect(await e.r.store.resetForSession(L, defaultCfg({ sessionId: 'new' }))).toBe(true);
    expect(unlink.mock.calls[0]![1]).toEqual([e.h.k.cfg]);
    expect((await e.r.store.readCfg())!.sessionId).toBe('new');
  });

  it('resetForSession is leader-gated', async () => {
    await e.r.store.acquireLeader('other', 60_000);
    await e.h.setIssued(5);
    expect(await e.r.store.resetForSession(L, defaultCfg())).toBe(false);
    expect(await e.r.redis.get(e.h.k.issued)).toBe('5');
  });
});
