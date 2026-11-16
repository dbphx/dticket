import { randomUUID } from 'node:crypto';
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { MIN, T0, insertSession, makeController, reset, startEnv, stopEnv, ticks, type Env } from './helpers.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(async () => {
  vi.restoreAllMocks();
  await reset(e);
});

const pgSession = async (id: string) =>
  (await e.pg.pool.query('SELECT * FROM waiting_room_session WHERE id = $1', [id])).rows[0];
const cfg = async () => (await e.r.store.readCfg())!;
const sec = (ms: number) => Math.floor(ms / 1000);

describe('state transitions by time (§4.2)', () => {
  it('transitions SCHEDULED→PREQUEUE at prequeueAt and triggers opening at opensAt', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'SCHEDULED' });
    const hn = makeController(e, { t: T0 - 15 * MIN - 2_000 });

    let r = await hn.c.tickOnce();
    expect(r).toMatchObject({ leader: true, state: 'OFF', step: 0 });
    expect(r.transitioned).toBeUndefined();
    expect(await cfg()).toMatchObject({ state: 'OFF', sessionId: sid, epoch: 7, rate: 70, burst: 140, maxActive: 21_000 });

    r = await ticks(hn, 2); // reaches prequeueAt exactly
    expect(r.transitioned).toEqual(['OFF', 'PREQUEUE']);
    expect((await cfg()).state).toBe('PREQUEUE');
    expect((await pgSession(sid)).state).toBe('PREQUEUE');
    // PREQUEUE does not call numbers and does not run the active clock
    expect(await e.r.redis.get(e.h.k.activeClock)).toBeNull();

    hn.clock.set(T0 - 1);
    await hn.c.tickOnce();
    expect(hn.opening.calls).toBe(0);

    hn.clock.set(T0);
    r = await hn.c.tickOnce();
    expect(hn.opening.calls).toBe(1);
    expect(r.openingTriggered).toBe(true);
    expect(hn.opening.ctx?.leaderId).toBe('ctl-A');
    expect(hn.opening.ctx?.signal.aborted).toBe(false);
    // the job seals and moves the state itself; the controller does not write OPENING first (W6)
    expect((await cfg()).state).toBe('PREQUEUE');

    await ticks(hn, 2); // job still running → not started again
    expect(hn.opening.calls).toBe(1);

    hn.opening.reject(new Error('boom'));
    await new Promise((res) => setImmediate(res));
    expect(hn.logger.lines.some((l) => l.level === 'error' && /opening/i.test(l.msg))).toBe(true);
    await ticks(hn, 1); // still PREQUEUE after a failed run → retried
    expect(hn.opening.calls).toBe(2);
  });

  it('re-triggers the opening job when found in OPENING without one running (leader failover)', async () => {
    await insertSession(e.pg.pool, { state: 'OPENING' });
    const hn = makeController(e, { t: T0 + 1_000 });
    await hn.c.tickOnce();
    expect((await cfg()).state).toBe('OPENING');
    expect(hn.opening.calls).toBe(1);
    expect(await e.r.redis.get(e.h.k.serving)).toBeNull();
  });

  it('ACTIVE→DRAINING at closesAt; DRAINING→ENDED when serving>=issued and active empty', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE', closesAt: T0 + MIN });
    await e.h.setIssued(100);
    const hn = makeController(e, { t: T0 + 30_000 });
    expect((await hn.c.tickOnce()).state).toBe('ACTIVE');

    hn.clock.set(T0 + MIN);
    const r = await hn.c.tickOnce();
    expect(r.transitioned).toEqual(['ACTIVE', 'DRAINING']);
    expect((await cfg()).state).toBe('DRAINING');
    expect((await pgSession(sid)).state).toBe('DRAINING');

    const [s] = await e.r.redis.time();
    await e.r.redis.zadd(e.h.k.active, (Number(s) + 600) * 1000, 'jti-live');
    await ticks(hn, 3);
    expect(await e.r.redis.get(e.h.k.serving)).toBe('100');
    expect((await cfg()).state).toBe('DRAINING'); // somebody is still in checkout

    await e.r.redis.del(e.h.k.active);
    const end = await ticks(hn, 1);
    expect(end.transitioned).toEqual(['DRAINING', 'OFF']);
    expect((await cfg()).state).toBe('OFF');
    expect((await pgSession(sid)).state).toBe('ENDED');
    expect(await e.repo.liveSession()).toBeNull();
  });

  it('PAUSED→DRAINING at closesAt', async () => {
    await insertSession(e.pg.pool, { state: 'PAUSED', closesAt: T0 + MIN });
    const hn = makeController(e, { t: T0 + MIN });
    const r = await hn.c.tickOnce();
    expect(r.transitioned).toEqual(['PAUSED', 'DRAINING']);
  });
});

describe('advance (§6.1 steps 4, 7, 10; §6.3)', () => {
  it('advances serving by computeStep and records passed + serving_log', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(1_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    // first 60 s after open: ratio 0.8 → ceil(70 / 0.8) = 88
    const r1 = await hn.c.tickOnce();
    expect(r1).toMatchObject({ leader: true, state: 'ACTIVE', step: 88, serving: 88, issued: 1_000, brakeFactor: 1 });
    const r2 = await ticks(hn, 1);
    expect(r2).toMatchObject({ step: 88, serving: 176 });

    const passed = await e.r.redis.zrange(e.h.k.passed, 0, -1, 'WITHSCORES');
    expect(passed).toEqual(['0000000000001000', '88', '0000000000002000', '176']);
    const log = await e.pg.pool.query(
      'SELECT active_clock_ms, serving, issued FROM waiting_room_serving_log WHERE session_id=$1 ORDER BY 1', [sid]);
    expect(log.rows.map((x) => [Number(x.active_clock_ms), Number(x.serving), Number(x.issued)]))
      .toEqual([[1_000, 88, 1_000], [2_000, 176, 1_000]]);
  });

  it('uses the redeemRatio (t−120..t−20) and backlog (t−60..t) windows on the injected clock', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const now = T0 + 300_000;
    const t = sec(now);
    // ratio window: 1000 called / 500 redeemed → 0.5 → step = ceil(70 / 0.5) = 140
    await e.r.redis.hset(e.h.k.stats(t - 100), { called: '1000', redeems: '500' });
    const hn = makeController(e, { t: now });
    expect((await hn.c.tickOnce()).step).toBe(140);

    // backlog: called60 2000 * 0.5 − redeems60 0 = 1000 > 70 * 10 → step 0
    await e.r.redis.hset(e.h.k.stats(t - 10), { called: '2000' });
    hn.clock.set(now);
    expect((await hn.c.tickOnce()).step).toBe(0);
  });

  it('does not call numbers when active ≥ 90% of maxActive', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', maxActive: 10 });
    await e.h.setIssued(1_000);
    const [s] = await e.r.redis.time();
    for (let i = 0; i < 9; i++) await e.r.redis.zadd(e.h.k.active, (Number(s) + 600) * 1000, `j${i}`);
    const hn = makeController(e, { t: T0 + 10_000 });
    expect((await hn.c.tickOnce()).step).toBe(0);
  });

  it('does not advance in PAUSED; activeClock frozen in hardPause', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(1_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    expect(await e.r.redis.get(e.h.k.serving)).toBe('88');

    // admin pause (Task 10: PG only; the sync applies it)
    await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'PAUSED', updated_at = clock_timestamp() WHERE id = $1`, [sid]);
    const p = await ticks(hn, 2);
    expect(p).toMatchObject({ state: 'PAUSED', step: 0, serving: 88 });
    expect(await e.r.redis.get(e.h.k.activeClock)).toBe('3000'); // window keeps running in PAUSED

    await e.repo.setHardPause(sid, true);
    const hp = await ticks(hn, 3);
    expect(hp).toMatchObject({ state: 'PAUSED', step: 0, serving: 88 });
    expect((await cfg()).hardPause).toBe(true);
    expect(await e.r.redis.get(e.h.k.activeClock)).toBe('3000');
  });

  it('hardPause in ACTIVE: no numbers called and activeClock frozen', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', hardPause: true });
    await e.h.setIssued(1_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    const r = await ticks(hn, 2);
    expect(r).toMatchObject({ state: 'ACTIVE', step: 0, serving: 0 });
    expect(Number(await e.r.redis.get(e.h.k.activeClock) ?? 0)).toBe(0);
  });

  it('prunes expired members of active (§6.1 step 6)', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const [s] = await e.r.redis.time();
    await e.r.redis.zadd(e.h.k.active, (Number(s) - 10) * 1000, 'gone', (Number(s) + 600) * 1000, 'live');
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    expect(await e.r.redis.zrange(e.h.k.active, 0, -1)).toEqual(['live']);
  });

  it('advancePerSec is the mean actual step over the last 30 ticks', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(200); // 88 + 88 + 24, then 0
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await ticks(hn, 3);
    expect(hn.c.advancePerSec()).toBe(50); // (88 + 88 + 24 + 0) / 4
    await ticks(hn, 40);
    expect(hn.c.advancePerSec()).toBe(0);
  });
});

describe('version sync (§6.1 step 3)', () => {
  it('rewrites cfg from a newer PG session row, keeping state/brakeFactor/gen/epoch from Redis', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await e.h.patchCfg({ state: 'PAUSED', gen: 4, brakeFactor: 0.5, epoch: 7 });
    await e.pg.pool.query(
      `UPDATE waiting_room_session SET state = 'PAUSED', rate = 100, message_vi = 'xin chào', burst = 500, updated_at = now() + interval '1 second' WHERE id = $1`, [sid]);
    await ticks(hn, 1);
    const c = await cfg();
    expect(c).toMatchObject({ state: 'PAUSED', gen: 4, brakeFactor: 0.5, rate: 100, burst: 500, maxActive: 30_000, messageVi: 'xin chào' });
    expect(c.version).toBe((await pgSession(sid)).updated_at.getTime());
  });
});

describe('recovery (§6.1 step 2)', () => {
  it('runs recovery and skips the rest of the tick when needed', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(1_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    hn.recovery.need = true;
    await e.r.redis.del(e.h.k.boot);
    const r = await hn.c.tickOnce();
    expect(r.recovering).toBe(true);
    expect(hn.recovery.runs).toEqual(['BOOT_MISSING']);
    expect(hn.recovery.ctx?.leaderId).toBe('ctl-A');
    expect(await e.r.redis.get(e.h.k.serving)).toBeNull();
    expect(await e.r.store.readCfg()).toBeNull();
  });
});

describe('ceiling (§5.5)', () => {
  it('raises ceiling in PG before Redis when headroom < 25000', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(10_000);
    await e.h.setCeiling(30_000);
    const raise = vi.spyOn(e.repo, 'raiseCeiling');
    const set = vi.spyOn(e.r.store, 'setCeiling');
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    expect(raise).toHaveBeenCalledWith(sid, 60_000);
    expect(set).toHaveBeenCalledWith('ctl-A', 60_000);
    expect(raise.mock.invocationCallOrder[0]!).toBeLessThan(set.mock.invocationCallOrder[0]!);
    expect(Number((await pgSession(sid)).issued_ceiling)).toBe(60_000);
    expect(await e.r.redis.get(e.h.k.ceiling)).toBe('60000');

    await ticks(hn, 1); // headroom 60k − 10k ≥ 25k: nothing to do
    expect(raise).toHaveBeenCalledTimes(1);
  });

  it('does not touch the Redis ceiling when the PG write fails', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(10_000);
    await e.h.setCeiling(30_000);
    vi.spyOn(e.repo, 'raiseCeiling').mockRejectedValue(new Error('pg down'));
    const set = vi.spyOn(e.r.store, 'setCeiling');
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    expect(set).not.toHaveBeenCalled();
    expect(await e.r.redis.get(e.h.k.ceiling)).toBe('30000');
  });
});

describe('brake (§6.4)', () => {
  it('brake: api5xx 3% → brakeFactor 0 and step 0', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    const sick = () => hn.metrics.set({ api5xxPct: 3, holdP95Ms: 100, pgCpu: 10, ts: hn.clock.t });
    sick();
    for (let i = 0; i < 4; i++) {
      expect((await hn.c.tickOnce()).brakeFactor).toBe(1);
      hn.clock.add(1_000); sick();
    }
    const r5 = await hn.c.tickOnce(); // 5th tick evaluates health
    expect(r5.brakeFactor).toBe(0);
    expect((await cfg()).brakeFactor).toBe(0);
    hn.clock.add(1_000);
    expect(await hn.c.tickOnce()).toMatchObject({ step: 0, brakeFactor: 0 });
  });

  it('autoBrake=false skips the brake and keeps the factor at 1', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', autoBrake: false });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    hn.metrics.set({ api5xxPct: 50, holdP95Ms: 100, pgCpu: 10, ts: T0 + 20_000 });
    const r = await ticks(hn, 10);
    expect(r.brakeFactor).toBe(1);
    expect(r.step).toBeGreaterThan(0);
    expect((await cfg()).brakeFactor).toBe(1);
  });
});

describe('holdsUsed sync (§9.1)', () => {
  it('syncs holdsUsed to PG every 5 ticks', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const admit = async (holdsUsed: number) => {
      const jti = randomUUID();
      const cid = randomUUID();
      await e.repo.insertAdmission({
        jti, sessionId: sid, customerId: cid, seq: 1, kid: 'k1', token: 't', redeemedAt: new Date(T0),
        expiresAt: new Date(T0 + 15 * MIN), holdsUsed, releasedAt: null, revokedAt: null,
      });
      return { jti, cid };
    };
    const a = await admit(0);
    const b = await admit(1);
    const stale = await admit(0);
    await e.h.putEntry(a.cid, { status: 'ADMITTED', jti: a.jti, holdsUsed: 2 });
    await e.h.putEntry(b.cid, { status: 'ADMITTED', jti: b.jti, holdsUsed: 1 });
    await e.h.putEntry(stale.cid, { status: 'ADMITTED', jti: randomUUID(), holdsUsed: 5 }); // newer admission
    const sync = vi.spyOn(e.repo, 'syncHoldsUsed');
    const holds = async (jti: string) =>
      (await e.pg.pool.query('SELECT holds_used FROM waiting_room_admission WHERE jti=$1', [jti])).rows[0].holds_used;

    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await ticks(hn, 3);
    expect(await holds(a.jti)).toBe(0);
    await ticks(hn, 1); // 5th tick
    expect(sync).toHaveBeenCalledTimes(1);
    expect(sync).toHaveBeenCalledWith([{ jti: a.jti, holdsUsed: 2 }]);
    expect(await holds(a.jti)).toBe(2);
    expect(await holds(stale.jti)).toBe(0);
  });
});

describe('PG outage (§9.2)', () => {
  it('PG unwritable for 30s → hardPause set automatically and audited', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();

    const down = () => Promise.reject(new Error('pg down'));
    const methods = ['liveSession', 'appendServingLog', 'raiseCeiling', 'updateSessionState', 'syncHoldsUsed',
      'activeAdmissions', 'audit', 'setHardPause', 'latestServing'] as const;
    for (const m of methods) vi.spyOn(e.repo, m).mockImplementation(down as never);

    await ticks(hn, 30); // failures at +1s..+30s → streak 29 s
    expect((await cfg()).hardPause).toBe(false);
    const r = await ticks(hn, 1); // streak reaches 30 s
    expect(r.hardPause).toBe(true);
    expect((await cfg()).hardPause).toBe(true);
    expect(Math.abs(hn.c.autoHardPausedAt! - Date.now())).toBeLessThan(5_000); // Redis TIME
    const serving = r.serving;
    expect((await ticks(hn, 2)).serving).toBe(serving); // no numbers called while hard-paused

    vi.restoreAllMocks();
    await ticks(hn, 1); // PG back: audit flushed, pause persisted in PG
    const audits = await e.pg.pool.query(`SELECT * FROM audit_log WHERE action = 'WR_AUTO_HARD_PAUSE'`);
    expect(audits.rows).toHaveLength(1);
    expect(audits.rows[0].target).toBe(sid);
    expect(audits.rows[0].details).toMatchObject({ reason: 'PG_UNWRITABLE' });
    expect((await pgSession(sid)).hard_pause).toBe(true);

    await ticks(hn, 3); // never auto-cleared, audited once
    expect((await cfg()).hardPause).toBe(true);
    expect((await e.pg.pool.query(`SELECT count(*)::int n FROM audit_log`)).rows[0].n).toBe(1);

    // PG hard_pause=false alone (newer updated_at) is not a resume: the auto-pause stays (T10 safety fix)
    await e.repo.setHardPause(sid, false);
    await ticks(hn, 1);
    expect((await cfg()).hardPause).toBe(true);
    // an admin resume (hard_pause_cleared_at after the pause) is honoured
    await e.pg.pool.query(
      `UPDATE waiting_room_session SET hard_pause_cleared_at = $2, updated_at = clock_timestamp() WHERE id = $1`,
      [sid, new Date(Date.now() + 1000)]);
    await ticks(hn, 1);
    expect((await cfg()).hardPause).toBe(false);
  });

  it('a short PG blip does not pause', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    const spy = vi.spyOn(e.repo, 'appendServingLog').mockRejectedValue(new Error('pg down'));
    await ticks(hn, 20);
    spy.mockRestore();
    await ticks(hn, 1);
    vi.spyOn(e.repo, 'appendServingLog').mockRejectedValue(new Error('pg down'));
    await ticks(hn, 20);
    expect((await cfg()).hardPause).toBe(false);
  });
});

describe('concurrent cfg writers (fix round 1, Important #1)', () => {
  it('a seal landing between readCfg and the brake write is not reverted', async () => {
    await insertSession(e.pg.pool, { state: 'PREQUEUE' });
    const hn = makeController(e, { t: T0 - MIN }); // before opensAt: the controller itself does not trigger the job
    vi.spyOn(hn.metrics, 'read').mockImplementation(async () => {
      await e.r.store.sealPrequeue('ctl-A'); // the opening job, mid-tick
      return { api5xxPct: 3, holdP95Ms: 100, pgCpu: 10, ts: hn.clock.t };
    });
    await hn.c.tickOnce();
    expect((await cfg()).state).toBe('PREQUEUE');
    await e.r.store.join('pre-1', null); // needs the seeded cfg
    await ticks(hn, 4); // 5th tick: brake evaluation after the seal
    const c = await cfg();
    expect(c.state).toBe('OPENING');
    expect(c.brakeFactor).toBe(0);
    expect(await e.r.redis.smembers(e.h.k.preSnap)).toEqual(['pre-1']);
  });

  it('ACTIVE (+gen) landing between readCfg and the sync write is kept', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'OPENING' });
    const hn = makeController(e, { t: T0 + 1_000 });
    await hn.c.tickOnce();
    expect(await cfg()).toMatchObject({ state: 'OPENING', gen: 0 });
    await e.pg.pool.query(
      `UPDATE waiting_room_session SET message_vi = 'mới', updated_at = now() + interval '1 second' WHERE id = $1`, [sid]);
    const orig = e.r.store.readCfg.bind(e.r.store);
    vi.spyOn(e.r.store, 'readCfg').mockImplementationOnce(async () => {
      const snap = await orig();
      await e.r.redis.hset(e.h.k.cfg, { state: 'ACTIVE', gen: '1' }); // the opening job finishing
      return snap;
    });
    await ticks(hn, 1);
    expect(await cfg()).toMatchObject({ state: 'ACTIVE', gen: 1, messageVi: 'mới' });
  });

  it('a time-based transition is a CAS: a concurrent state change wins', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE', closesAt: T0 + MIN });
    const hn = makeController(e, { t: T0 + 30_000 });
    await hn.c.tickOnce();
    const orig = e.r.store.counters.bind(e.r.store);
    vi.spyOn(e.r.store, 'counters').mockImplementationOnce(async () => {
      // admin pause landing mid-tick (PG, then the CAS of another tick/instance)
      await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'PAUSED' WHERE id = $1`, [sid]);
      await e.r.redis.hset(e.h.k.cfg, 'state', 'PAUSED');
      return orig();
    });
    hn.clock.set(T0 + MIN);
    const r = await hn.c.tickOnce();
    expect(r.transitioned).toBeUndefined();
    expect((await cfg()).state).toBe('PAUSED');
    expect((await pgSession(sid)).state).toBe('PAUSED');
    // next tick sees PAUSED past closesAt and drains normally
    expect((await ticks(hn, 1)).transitioned).toEqual(['PAUSED', 'DRAINING']);
  });
});

describe('PG state catch-up (fix round 1, Minor #3)', () => {
  it('re-writes PG when Redis already made a forward transition the PG write missed', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE', closesAt: T0 + MIN });
    await e.h.setIssued(100);
    const [s] = await e.r.redis.time();
    await e.r.redis.zadd(e.h.k.active, (Number(s) + 600) * 1000, 'jti-live'); // keeps DRAINING open
    const hn = makeController(e, { t: T0 + MIN });
    vi.spyOn(e.repo, 'updateSessionState').mockRejectedValueOnce(new Error('pg blip'));
    expect((await hn.c.tickOnce()).transitioned).toEqual(['ACTIVE', 'DRAINING']);
    expect((await pgSession(sid)).state).toBe('ACTIVE');
    await ticks(hn, 1);
    expect((await pgSession(sid)).state).toBe('DRAINING');

    // DRAINING→ENDED with a failed PG write: the live session (still DRAINING in PG) is ended next tick
    expect(await e.r.redis.get(e.h.k.serving)).toBe('100');
    await e.r.redis.del(e.h.k.active);
    vi.spyOn(e.repo, 'updateSessionState').mockRejectedValueOnce(new Error('pg blip'));
    expect((await ticks(hn, 1)).transitioned).toEqual(['DRAINING', 'OFF']);
    expect((await pgSession(sid)).state).toBe('DRAINING');
    await ticks(hn, 1);
    expect((await pgSession(sid)).state).toBe('ENDED');
  });

  it('a former leader drops its pending auto-pause instead of writing PG later', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    for (const m of ['liveSession', 'appendServingLog', 'raiseCeiling', 'syncHoldsUsed', 'activeAdmissions', 'audit', 'setHardPause'] as const) {
      vi.spyOn(e.repo, m).mockImplementation((() => Promise.reject(new Error('pg down'))) as never);
    }
    await ticks(hn, 31);
    expect((await cfg()).hardPause).toBe(true);
    await e.r.redis.set(e.h.k.leader, 'ctl-B', 'PX', 60_000); // lost leadership
    expect((await ticks(hn, 1)).leader).toBe(false);
    vi.restoreAllMocks();
    await e.r.redis.del(e.h.k.leader);
    await ticks(hn, 2); // leader again, PG back
    expect((await e.pg.pool.query(`SELECT count(*)::int n FROM audit_log`)).rows[0].n).toBe(0);
    expect((await pgSession(sid)).hard_pause).toBe(false);
  });
});

describe('Task 8: gap skip and new-session reset', () => {
  it('§6.3: N inside the recovery gap jumps to its end in one tick, uncounted; gap then removed', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(60_000);
    await e.h.setServing(30);
    await e.r.redis.zadd(e.h.k.gap, 31, '31:50030');
    const hn = makeController(e, { t: T0 + 10_000 });
    const r = await hn.c.tickOnce();
    expect(r).toMatchObject({ step: 50_000, serving: 50_030 });
    expect(await e.r.redis.exists(e.h.k.gap)).toBe(0);
    const t = sec(T0 + 10_000);
    expect(Number((await e.r.redis.hget(e.h.k.stats(t), 'called')) ?? 0)).toBe(0); // gap numbers are nobody
    expect((await ticks(hn, 1)).step).toBe(88); // back to the normal step
  });

  it('a new session in PG resets every key of the old one (no epoch on keys), keeping the leader', async () => {
    const old = await insertSession(e.pg.pool, { state: 'ACTIVE', epoch: 7 });
    await e.h.setIssued(500);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await e.h.putEntry('old-cid', { seq: 3 });
    await e.pg.pool.query(`UPDATE waiting_room_session SET state='ENDED' WHERE id=$1`, [old]);
    const sid = await insertSession(e.pg.pool, { state: 'SCHEDULED', epoch: 8, prequeueAt: T0 + 60 * MIN, opensAt: T0 + 75 * MIN });
    const bootBefore = await e.r.redis.get(e.h.k.boot);
    const r = await ticks(hn, 1);
    expect(r).toMatchObject({ leader: true, state: 'OFF', issued: 0 });
    expect(await cfg()).toMatchObject({ sessionId: sid, epoch: 8, state: 'OFF' });
    expect(await e.r.store.getEntry('old-cid')).toBeNull();
    expect(await e.r.redis.get(e.h.k.leader)).toBe('ctl-A');
    expect(await e.r.redis.get(e.h.k.boot)).not.toBe(bootBefore);
  });
});
