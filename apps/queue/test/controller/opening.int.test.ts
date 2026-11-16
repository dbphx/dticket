// Spec 06 §6.2: crash-safe opening job (W6, W7).
import { createHash, randomBytes, randomUUID } from 'node:crypto';
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { WrOpeningJob, type OpeningHooks } from '../../src/controller/opening.js';
import { cfgToHash } from '../../src/redis/store.js';
import { defaultCfg } from '../redis/helpers.js';
import { AdminService } from '../../src/admin/admin.service.js';
import { insertSession, makeController, reset, startEnv, stopEnv, ticks, type Env } from './helpers.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(async () => {
  vi.restoreAllMocks();
  await reset(e);
});

const L = 'ctl-A';
const ctx = (signal = new AbortController().signal) => ({ leaderId: L, signal });

/** PG session in PREQUEUE, Redis cfg for it, leader L, `n` pre-queue members (joined through join.lua). */
async function prequeue(cids: string[], issued = 0): Promise<string> {
  const sid = await insertSession(e.pg.pool, { state: 'PREQUEUE' });
  await e.r.redis.hset(e.h.k.cfg, cfgToHash(defaultCfg({ state: 'PREQUEUE', sessionId: sid })));
  await e.repo.raiseCeiling(sid, 1_000_000); // PG first (§5.5)
  await e.r.redis.set(e.h.k.ceiling, '1000000');
  await e.h.setIssued(issued);
  await e.r.store.acquireLeader(L, 60_000);
  for (let i = 0; i < cids.length; i += 1000) {
    await Promise.all(cids.slice(i, i + 1000).map((c) => e.r.store.join(c, null)));
  }
  return sid;
}

async function seqMap(cids: string[]): Promise<Map<string, number | null>> {
  const p = e.r.redis.pipeline();
  for (const c of cids) p.hget(e.h.k.entry(c), 'seq');
  const res = (await p.exec())!;
  return new Map(cids.map((c, i) => {
    const v = res[i]![1] as string | null;
    return [c, v ? Number(v) : null];
  }));
}

async function pgSeqMap(sid: string): Promise<Map<string, number | null>> {
  const r = await e.pg.pool.query('SELECT customer_id, seq FROM waiting_room_ticket WHERE session_id=$1', [sid]);
  return new Map(r.rows.map((x) => [x.customer_id as string, x.seq === null ? null : Number(x.seq)]));
}

const uuids = (n: number) => Array.from({ length: n }, () => randomUUID());
/** Deterministic UUID-shaped ids, so a statistical test cannot flake (fixed cids + fixed seed). */
const fixedUuids = (n: number, tag: string) => Array.from({ length: n }, (_, i) => {
  const h = createHash('sha256').update(`${tag}:${i}`).digest('hex');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-4${h.slice(13, 16)}-8${h.slice(17, 20)}-${h.slice(20, 32)}`;
});

describe('opening job (§6.2)', () => {
  it('W6: pre users all get smaller seqs than users who joined during OPENING; ≈uniform (chi-square)', async () => {
    const pre = fixedUuids(10_000, 'w6');
    await prequeue(pre, 3);
    const late = uuids(500);
    const hooks: OpeningHooks = {
      // 500 people arrive while the job is shuffling
      afterSeal: async () => { await Promise.all(late.map((c) => e.r.store.join(c, null))); },
    };
    const seed = createHash('sha256').update('w6-seed').digest(); // fixed: the test is deterministic
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks, seed: () => seed }).run(ctx());

    const preSeqs = await seqMap(pre);
    const lateSeqs = await seqMap(late);
    const ps = [...preSeqs.values()] as number[];
    expect(ps.every((s) => typeof s === 'number')).toBe(true);
    expect(new Set(ps).size).toBe(10_000);
    expect(Math.min(...ps)).toBe(4);
    expect(Math.max(...ps)).toBe(10_003);
    const ls = [...lateSeqs.values()] as number[];
    expect(Math.min(...ls)).toBeGreaterThan(Math.max(...ps));

    // join order decile × seq decile: 10×10 table, 100 expected per cell, df = 81, χ²(0.99) ≈ 113.5
    const table = Array.from({ length: 10 }, () => new Array<number>(10).fill(0));
    pre.forEach((c, i) => {
      const s = preSeqs.get(c)! - 4;
      table[Math.floor(i / 1000)]![Math.floor(s / 1000)]!++;
    });
    const chi = table.flat().reduce((a, o) => a + (o - 100) ** 2 / 100, 0);
    expect(chi).toBeLessThan(113.5);
  }, 60_000);

  it('OPENING persists all assignments to PG before state becomes ACTIVE and gen increments', async () => {
    const pre = uuids(12_000); // > 2 lots of 5000
    const sid = await prequeue(pre);
    let seenAtBeforeActive: Map<string, number | null> | null = null;
    const hooks: OpeningHooks = {
      beforeActive: async () => {
        seenAtBeforeActive = await pgSeqMap(sid);
        expect((await e.r.store.readCfg())!.state).toBe('OPENING');
      },
    };
    const genBefore = (await e.r.store.readCfg())!.gen;
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks }).run(ctx());

    expect(seenAtBeforeActive!.size).toBe(12_000);
    const redis = await seqMap(pre);
    for (const c of pre) expect(seenAtBeforeActive!.get(c)).toBe(redis.get(c));
    const cfg = (await e.r.store.readCfg())!;
    expect(cfg.state).toBe('ACTIVE');
    expect(cfg.gen).toBe(genBefore + 1);
    expect((await e.repo.liveSession())!.state).toBe('ACTIVE');
    const batch = (await e.repo.openBatch(sid))!;
    expect(batch).toMatchObject({ batchNo: 1, baseSeq: 1, size: 12_000, status: 'ASSIGNED' });
    expect(await e.r.redis.exists(e.h.k.preSnap, e.h.k.openSeal)).toBe(0);
    // ceiling ≥ issued + 50 000, PG first
    const s = (await e.repo.liveSession())!;
    expect(s.issuedCeiling).toBeGreaterThanOrEqual(62_000);
    expect(Number(await e.r.redis.get(e.h.k.ceiling))).toBe(s.issuedCeiling);
    const st = (await e.pg.pool.query('SELECT status FROM waiting_room_ticket WHERE session_id=$1 GROUP BY status', [sid])).rows;
    expect(st).toEqual([{ status: 'WAITING' }]);
    const audit = (await e.pg.pool.query(`SELECT details FROM audit_log WHERE action='WR_OPENING'`)).rows;
    expect(audit).toHaveLength(1);
    expect(audit[0].details).toMatchObject({ seed: batch.seed.toString('hex'), size: 12_000, assigned: 12_000, dropped: 0 });
    expect(typeof audit[0].details.durationMs).toBe('number');
  }, 60_000);

  it('drops users who left after the seal; their number stays a gap', async () => {
    const pre = uuids(20);
    const sid = await prequeue(pre);
    const gone = pre.slice(0, 3);
    const hooks: OpeningHooks = { afterSeal: async () => { for (const c of gone) await e.r.store.leave(c); } };
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks }).run(ctx());
    const m = await seqMap(pre);
    for (const c of gone) {
      expect(m.get(c)).toBeNull();
      expect((await e.r.store.getEntry(c))!.status).toBe('ABANDONED');
    }
    const kept = pre.slice(3).map((c) => m.get(c)!);
    expect(new Set(kept).size).toBe(17);
    expect(kept.every((s) => s >= 1 && s <= 20)).toBe(true);
    expect((await pgSeqMap(sid)).size).toBe(17);
    const audit = (await e.pg.pool.query(`SELECT details FROM audit_log WHERE action='WR_OPENING'`)).rows[0];
    expect(audit.details).toMatchObject({ size: 20, assigned: 17, dropped: 3 });
  });

  it('W7: crash after seal / mid-batch / before ACTIVE → rerun gives identical cid→seq, no gaps or dupes', async () => {
    const pre = uuids(11_000);
    const seed = randomBytes(32);
    const baseline = async () => {
      await reset(e);
      await prequeue(pre, 10);
      await new WrOpeningJob({ store: e.r.store, repo: e.repo, seed: () => seed }).run(ctx());
      return seqMap(pre);
    };
    const want = await baseline();
    expect(new Set(want.values()).size).toBe(11_000);

    const boom = () => { throw new Error('crash'); };
    const points: [string, OpeningHooks][] = [
      ['after seal', { afterSeal: boom }],
      ['mid-batch', { afterLot: (i) => { if (i === 0) boom(); } }],
      ['before ACTIVE', { beforeActive: boom }],
    ];
    for (const [name, hooks] of points) {
      await reset(e);
      const sid = await prequeue(pre, 10);
      // a crash: a different random seed would be drawn on the rerun, the stored batch row must win
      let n = 0;
      const seedFn = () => (n++ === 0 ? seed : randomBytes(32));
      await expect(new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks, seed: seedFn }).run(ctx()), name)
        .rejects.toThrow('crash');
      expect((await e.r.store.readCfg())!.state, name).toBe('OPENING');
      await new WrOpeningJob({ store: e.r.store, repo: e.repo, seed: seedFn }).run(ctx());

      const got = await seqMap(pre);
      expect(got, name).toEqual(want);
      expect(await pgSeqMap(sid), name).toEqual(want);
      expect((await e.r.store.readCfg())!.state, name).toBe('ACTIVE');
      // newcomers after the rerun still get numbers above the block
      const fresh = await e.r.store.join(randomUUID(), null);
      expect(fresh).toMatchObject({ kind: 'NEW', entry: { seq: 11_011 } });
    }
  }, 120_000);

  it('does nothing when openLock is held by someone else; leader-gated', async () => {
    const pre = uuids(5);
    await prequeue(pre);
    await e.r.redis.set(e.h.k.openLock, 'other', 'PX', 10_000);
    await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx());
    expect((await e.r.store.readCfg())!.state).toBe('PREQUEUE');

    await e.r.redis.del(e.h.k.openLock);
    await e.r.redis.set(e.h.k.leader, 'ctl-B', 'PX', 10_000);
    await expect(new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx())).resolves.toBeUndefined();
    expect((await e.r.store.readCfg())!.state).toBe('PREQUEUE');
  });

  it('openLock is per run: a concurrent run of the same leader neither runs nor releases the lock', async () => {
    const pre = uuids(5);
    await prequeue(pre);
    let lockDuring: string | null = null;
    const hooks: OpeningHooks = {
      afterSeal: async () => {
        await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx()); // same leaderId
        lockDuring = await e.r.redis.get(e.h.k.openLock);
      },
    };
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks }).run(ctx());
    expect(lockDuring).toMatch(new RegExp(`^${L}:`));
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    expect(await e.r.redis.get(e.h.k.openLock)).toBeNull();
    const audit = (await e.pg.pool.query(`SELECT count(*)::int AS n FROM audit_log WHERE action='WR_OPENING'`)).rows[0];
    expect(audit.n).toBe(1);
  });

  it('crash between the PG and Redis halves of a lot, then the customer leaves: PG ends ABANDONED', async () => {
    const pre = uuids(10);
    const sid = await prequeue(pre);
    const spy = vi.spyOn(e.r.store, 'assignOpen').mockRejectedValueOnce(new Error('crash'));
    await expect(new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx())).rejects.toThrow('crash');
    spy.mockRestore();
    const gone = pre[0]!;
    expect((await e.repo.ticket(sid, gone))!.status).toBe('WAITING'); // PG got the seq, Redis did not
    await e.r.store.leave(gone);
    const en = (await e.r.store.getEntry(gone))!;
    // the 1 s writer flushes the leave
    await e.repo.upsertTicketsSync(sid, [{ customerId: gone, seq: en.seq, status: en.status, firstTryAtClock: null,
      joinedAt: new Date(), updatedAt: new Date(), clientIp: null, deviceHash: null }]);
    await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx());
    expect(await e.repo.ticket(sid, gone)).toMatchObject({ status: 'ABANDONED', seq: null });
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    const others = await seqMap(pre.slice(1));
    expect(new Set(others.values()).size).toBe(9);
  });

  it('stops cleanly between lots when the signal aborts; a rerun finishes', async () => {
    const pre = uuids(11_000);
    const sid = await prequeue(pre);
    const ac = new AbortController();
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks: { afterLot: () => ac.abort() } }).run(ctx(ac.signal));
    expect((await e.r.store.readCfg())!.state).toBe('OPENING');
    expect((await pgSeqMap(sid)).size).toBe(5_000);
    expect(await e.r.redis.get(e.h.k.openLock)).toBeNull();
    await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx());
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    expect(new Set((await seqMap(pre)).values()).size).toBe(11_000);
  }, 60_000);
});

describe('admin end during OPENING (Task 10 fix 1: CAS state writes)', () => {
  const endInPg = (sid: string) =>
    e.pg.pool.query(`UPDATE waiting_room_session SET state = 'ENDED', updated_at = clock_timestamp() WHERE id = $1`, [sid]);
  const pgState = async (sid: string) =>
    (await e.pg.pool.query('SELECT state FROM waiting_room_session WHERE id = $1', [sid])).rows[0].state;

  it('end landing as the job finishes: PG stays ENDED and Redis converges to OFF', async () => {
    const sid = await prequeue(uuids(20));
    const orig = e.r.store.finishOpening.bind(e.r.store);
    // the admin ends the session between the job's last PG check and its Redis finish
    vi.spyOn(e.r.store, 'finishOpening').mockImplementationOnce(async (id: string) => {
      await endInPg(sid);
      return orig(id);
    });
    await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx());
    expect(await pgState(sid)).toBe('ENDED');
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE'); // flipped before the PG CAS failed
    const hn = makeController(e);
    await hn.c.tickOnce();
    expect((await e.r.store.readCfg())!.state).toBe('OFF');
    expect(await pgState(sid)).toBe('ENDED');
  });

  it('end before the finish: Redis never goes ACTIVE', async () => {
    const sid = await prequeue(uuids(20));
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks: { beforeActive: () => endInPg(sid).then(() => {}) } }).run(ctx());
    expect(await pgState(sid)).toBe('ENDED');
    expect((await e.r.store.readCfg())!.state).toBe('OPENING');
    await makeController(e).c.tickOnce();
    expect((await e.r.store.readCfg())!.state).toBe('OFF');
  });

  it('timed transitions do not resurrect an ENDED session (SCHEDULED + prequeueAt)', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'SCHEDULED' });
    const hn = makeController(e, { t: Date.UTC(2026, 11, 1, 3, 0, 0) - 20 * 60_000 });
    await hn.c.tickOnce(); // seeds OFF
    const orig = e.r.store.counters.bind(e.r.store);
    vi.spyOn(e.r.store, 'counters').mockImplementationOnce(async () => { await endInPg(sid); return orig(); });
    hn.clock.set(Date.UTC(2026, 11, 1, 3, 0, 0) - 10 * 60_000); // past prequeueAt
    await hn.c.tickOnce();
    expect(await pgState(sid)).toBe('ENDED');
    await hn.c.tickOnce();
    expect((await e.r.store.readCfg())!.state).toBe('OFF');
  });
});

describe('S3: ceiling raised before the seal', () => {
  it('a join right after sealing a pre-queue bigger than the ceiling gap gets a number (no WR_RECOVERING)', async () => {
    const sid = await prequeue(uuids(60));
    // the ceiling the controller kept in PREQUEUE (issued 0 + block), here smaller than the pre-queue
    await e.pg.pool.query('UPDATE waiting_room_session SET issued_ceiling = 40 WHERE id = $1', [sid]);
    await e.r.redis.set(e.h.k.ceiling, '40');
    let joined: Awaited<ReturnType<typeof e.r.store.join>> | null = null;
    const hooks: OpeningHooks = { afterSeal: async () => { joined = await e.r.store.join(randomUUID(), null); } };
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks }).run(ctx());
    expect(joined!.kind).toBe('NEW');
    expect((joined as unknown as { entry: { seq: number } }).entry.seq).toBe(61);
    const pgCeiling = Number((await e.pg.pool.query('SELECT issued_ceiling FROM waiting_room_session WHERE id = $1', [sid])).rows[0].issued_ceiling);
    expect(pgCeiling).toBeGreaterThanOrEqual(60 + 50_000);
    expect(Number(await e.r.redis.get(e.h.k.ceiling))).toBeLessThanOrEqual(pgCeiling); // PG first
  });
});

describe('M1: crash between Redis ACTIVE and PG ACTIVE', () => {
  const pgState = async (sid: string) =>
    (await e.pg.pool.query('SELECT state FROM waiting_room_session WHERE id = $1', [sid])).rows[0].state;
  const audits = async (sid: string, action: string) =>
    (await e.pg.pool.query('SELECT details FROM audit_log WHERE target = $1 AND action = $2', [sid, action])).rows;
  const boom = () => { throw new Error('crash after finish'); };

  it('next leader tick sets PG ACTIVE (audited); admin hard-pause works; closesAt ends the session in PG for good', async () => {
    const sid = await prequeue(uuids(20));
    await expect(new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks: { afterFinish: boom } }).run(ctx()))
      .rejects.toThrow('crash after finish');
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    expect(await pgState(sid)).toBe('OPENING');

    const hn = makeController(e);
    await hn.c.tickOnce();
    expect(await pgState(sid)).toBe('ACTIVE');
    expect(await audits(sid, 'WR_OPENING_RECONCILED')).toHaveLength(1);

    const admin = new AdminService({ repo: e.repo, store: e.r.store });
    await admin.action(sid, 'hard-pause', randomUUID());
    expect(await pgState(sid)).toBe('PAUSED');
    await admin.action(sid, 'resume', randomUUID());
    expect(await pgState(sid)).toBe('ACTIVE');

    const closesAt = hn.clock.t + 60_000;
    await e.pg.pool.query(
      `UPDATE waiting_room_session SET closes_at = $2, updated_at = clock_timestamp() WHERE id = $1`, [sid, new Date(closesAt)]);
    await hn.c.tickOnce(); // syncs cfg (closesAt) and applies the resume
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    hn.clock.set(closesAt + 1_000);
    for (let i = 0; i < 5 && (await e.r.store.readCfg())!.state !== 'OFF'; i++) await ticks(hn, 1);
    expect((await e.r.store.readCfg())!.state).toBe('OFF');
    expect(await pgState(sid)).toBe('ENDED');
    await ticks(hn, 3); // never reopened
    expect((await e.r.store.readCfg())!.state).toBe('OFF');
    expect(await pgState(sid)).toBe('ENDED');
    expect(hn.opening.calls).toBe(0);
  }, 30_000);

  it('the controller catching PG up while the job is between its halves: the job still writes WR_OPENING', async () => {
    const sid = await prequeue(uuids(10));
    const afterFinish = async () => { await e.repo.updateSessionState(sid, 'ACTIVE', ['OPENING']); };
    await new WrOpeningJob({ store: e.r.store, repo: e.repo, hooks: { afterFinish } }).run(ctx());
    expect(await pgState(sid)).toBe('ACTIVE');
    expect(await audits(sid, 'WR_OPENING')).toHaveLength(1);
  });

  it('Redis OPENING + PG SCHEDULED (PG PREQUEUE write lost) → PG PREQUEUE, so the job can finish', async () => {
    const sid = await prequeue(uuids(10));
    await e.r.store.sealPrequeue(L);
    await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'SCHEDULED' WHERE id = $1`, [sid]);
    const hn = makeController(e);
    await hn.c.tickOnce();
    expect(await pgState(sid)).toBe('PREQUEUE');
    await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx());
    expect((await e.r.store.readCfg())!.state).toBe('ACTIVE');
    expect(await pgState(sid)).toBe('ACTIVE');
  });

  it('Redis OFF + PG OPENING after the opening ran (left by the old bug) → PG ENDED, never reopened', async () => {
    const sid = await prequeue(uuids(10));
    await new WrOpeningJob({ store: e.r.store, repo: e.repo }).run(ctx());
    await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'OPENING' WHERE id = $1`, [sid]);
    await e.r.redis.hset(e.h.k.cfg, 'state', 'OFF');
    const hn = makeController(e);
    await ticks(hn, 2);
    expect(await pgState(sid)).toBe('ENDED');
    expect((await e.r.store.readCfg())!.state).toBe('OFF');
    expect(hn.opening.calls).toBe(0);
  });
});
