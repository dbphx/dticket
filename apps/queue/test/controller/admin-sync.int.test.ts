// Task 10: admin writes go to PG only; the controller's version sync applies them to Redis (state via the
// leader-gated CAS transition, hard_pause via patchCfg), and never clears an automatic hard-pause unless
// an admin resume newer than the pause says so.
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { MIN, T0, insertSession, makeController, reset, startEnv, stopEnv, ticks, type Env } from './helpers.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(async () => {
  vi.restoreAllMocks();
  await reset(e);
});

const cfg = async () => (await e.r.store.readCfg())!;
const pgState = async (id: string) =>
  (await e.pg.pool.query('SELECT state, hard_pause FROM waiting_room_session WHERE id = $1', [id])).rows[0];
/** What an admin action does in PG (state CAS lives in AdminService; here only the row change matters). */
const pgSet = (id: string, set: string, ...args: unknown[]) =>
  e.pg.pool.query(`UPDATE waiting_room_session SET ${set}, updated_at = clock_timestamp() WHERE id = $1`, [id, ...args]);

describe('PG-driven state changes', () => {
  it('ACTIVE ⇄ PAUSED and → DRAINING follow PG within one tick', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000); // people queued: DRAINING does not end at once
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    expect((await cfg()).state).toBe('ACTIVE');

    await pgSet(sid, `state = 'PAUSED'`);
    let r = await ticks(hn, 1);
    expect(r.state).toBe('PAUSED');
    expect((await cfg()).state).toBe('PAUSED');

    await pgSet(sid, `state = 'ACTIVE'`);
    expect((await ticks(hn, 1)).state).toBe('ACTIVE');

    await pgSet(sid, `state = 'DRAINING'`);
    r = await ticks(hn, 1);
    expect(r.state).toBe('DRAINING');
    expect((await pgState(sid)).state).toBe('DRAINING');
  });

  it('end: PG ENDED → Redis OFF from any state', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await e.h.setIssued(10); // people still queued: the controller would not end it on its own
    await pgSet(sid, `state = 'ENDED'`);
    const r = await ticks(hn, 1);
    expect(r.state).toBe('OFF');
    expect((await cfg()).state).toBe('OFF');
  });

  it('open-prequeue: PG PREQUEUE while Redis OFF → PREQUEUE before prequeueAt', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'SCHEDULED', opensAt: T0 + 60 * MIN });
    const hn = makeController(e, { t: T0 });
    await hn.c.tickOnce();
    expect((await cfg()).state).toBe('OFF');
    await pgSet(sid, `state = 'PREQUEUE'`);
    expect((await ticks(hn, 1)).state).toBe('PREQUEUE');
  });

  it('open: PG OPENING while Redis PREQUEUE triggers the opening job before opensAt', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'PREQUEUE', opensAt: T0 + 60 * MIN });
    const hn = makeController(e, { t: T0 });
    await hn.c.tickOnce();
    expect(hn.opening.calls).toBe(0);
    await pgSet(sid, `state = 'OPENING'`);
    const r = await ticks(hn, 1);
    expect(r.openingTriggered).toBe(true);
    expect(hn.opening.calls).toBe(1);
    // the job owns the seal (it writes OPENING); the controller does not write it
    expect((await cfg()).state).toBe('PREQUEUE');
    hn.opening.resolve();
  });

  it('open from SCHEDULED in one go: Redis OFF + PG OPENING → PREQUEUE, then the job', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'SCHEDULED', opensAt: T0 + 60 * MIN });
    const hn = makeController(e, { t: T0 });
    await hn.c.tickOnce();
    await pgSet(sid, `state = 'OPENING'`);
    expect((await ticks(hn, 1)).state).toBe('PREQUEUE');
    await ticks(hn, 1);
    expect(hn.opening.calls).toBe(1);
    hn.opening.resolve();
  });

  it('disallowed directions are ignored (PG ACTIVE never undoes Redis DRAINING)', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await e.h.patchCfg({ state: 'DRAINING' });
    await e.h.setIssued(5);
    await pgSet(sid, `rate = 71`);
    await ticks(hn, 1);
    expect((await cfg()).state).toBe('DRAINING');
    expect((await pgState(sid)).state).toBe('DRAINING'); // and PG catches up instead
  });
});

describe('hard pause', () => {
  it('admin hard-pause / resume toggle Redis hardPause through the sync', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await pgSet(sid, `state = 'PAUSED', hard_pause = true`);
    await ticks(hn, 1);
    expect(await cfg()).toMatchObject({ state: 'PAUSED', hardPause: true });
    await pgSet(sid, `state = 'ACTIVE', hard_pause = false, hard_pause_cleared_at = $2`, new Date(hn.clock.t));
    await ticks(hn, 1);
    expect(await cfg()).toMatchObject({ state: 'ACTIVE', hardPause: false });
  });

  it('T7 safety: an auto hard-pause survives a sync of hard_pause=false unless an admin resume is newer', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    // a previous leader auto-paused and died before persisting it to PG
    await e.h.patchCfg({ hardPause: true });
    await e.r.redis.hset(e.h.k.cfg, 'autoHardPausedAt', String(hn.clock.t));
    const pausedAt = hn.clock.t;

    // unrelated admin edit: PG hard_pause=false, no resume → stays paused
    await pgSet(sid, `message_vi = 'x'`);
    await ticks(hn, 1);
    expect(await cfg()).toMatchObject({ hardPause: true, messageVi: 'x', autoHardPausedAt: pausedAt });

    // a resume older than the pause does not count either
    await pgSet(sid, `hard_pause_cleared_at = $2`, new Date(pausedAt - 1000));
    await ticks(hn, 1);
    expect((await cfg()).hardPause).toBe(true);

    // an admin resume after the pause clears it
    await pgSet(sid, `hard_pause_cleared_at = $2`, new Date(pausedAt + 5000));
    await ticks(hn, 1);
    expect(await cfg()).toMatchObject({ hardPause: false, autoHardPausedAt: null });
  });

  it('the PG-outage auto-pause records autoHardPausedAt and a late flush does not undo a newer resume', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    const down = () => Promise.reject(new Error('pg down'));
    for (const m of ['liveSession', 'appendServingLog', 'raiseCeiling', 'updateSessionState', 'syncHoldsUsed',
      'activeAdmissions', 'audit', 'persistAutoHardPause', 'latestServing'] as const) {
      vi.spyOn(e.repo, m).mockImplementation(down as never);
    }
    const t0 = Date.now();
    await ticks(hn, 31);
    const c = await cfg();
    expect(c.hardPause).toBe(true);
    // M2: Redis TIME (shared with AdminService's resume stamp), not the controller's clock
    expect(c.autoHardPausedAt).toBeGreaterThanOrEqual(t0 - 2000);
    expect(c.autoHardPausedAt).toBeLessThanOrEqual(Date.now() + 2000);
    expect(hn.c.autoHardPausedAt).toBe(c.autoHardPausedAt);
    const pausedAt = c.autoHardPausedAt!;
    // while PG was "down" for the controller, an admin resumed (newer than the pause)
    await pgSet(sid, `hard_pause = false, hard_pause_cleared_at = $2`, new Date(pausedAt + 1000));
    vi.restoreAllMocks();
    await ticks(hn, 1);
    expect((await pgState(sid)).hard_pause).toBe(false); // the flush did not re-pause PG
    expect((await cfg()).hardPause).toBe(false);
    const a = await e.pg.pool.query(`SELECT details FROM audit_log WHERE action = 'WR_AUTO_HARD_PAUSE'`);
    expect(a.rows).toHaveLength(1);
  });
});

describe('writer-lag auto-pause (§9.2, T7/T9 handoff)', () => {
  it('max writerLag > 30 s → auto hard-pause, audited with reason WRITER_LAG', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    await e.r.redis.hset(e.h.k.writerLag, 'h1', `1000:${Date.now()}`, 'h2', `30000:${Date.now()}`);
    await ticks(hn, 5);
    expect((await cfg()).hardPause).toBe(false); // 30 000 is not over the limit

    await e.r.redis.hset(e.h.k.writerLag, 'h2', `30001:${Date.now()}`);
    await ticks(hn, 5);
    const c = await cfg();
    expect(c.hardPause).toBe(true);
    expect(Math.abs(c.autoHardPausedAt! - Date.now())).toBeLessThan(5_000); // Redis TIME (M2)
    expect(hn.c.autoHardPausedAt).toBe(c.autoHardPausedAt);
    await ticks(hn, 1);
    expect((await pgState(sid)).hard_pause).toBe(true);
    const a = await e.pg.pool.query(`SELECT details FROM audit_log WHERE action = 'WR_AUTO_HARD_PAUSE'`);
    expect(a.rows).toHaveLength(1);
    expect(a.rows[0].details).toMatchObject({ reason: 'WRITER_LAG', writerLagMs: 30001 });
  });

  it('reads `lagMs:publishedAtMs` fields and ignores instances that stopped publishing (stale > 30 s)', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.h.setIssued(100_000);
    const hn = makeController(e, { t: T0 + 10_000 });
    await hn.c.tickOnce();
    // a dead instance's last report would otherwise live on: the hash TTL is refreshed by the live ones
    await e.r.redis.hset(e.h.k.writerLag, 'dead', `90000:${Date.now() - 31_000}`, 'live', `100:${Date.now()}`);
    await ticks(hn, 5);
    expect((await cfg()).hardPause).toBe(false);
    await e.r.redis.hset(e.h.k.writerLag, 'live', `45000:${Date.now()}`);
    await ticks(hn, 5);
    expect((await cfg()).hardPause).toBe(true);
  });
});
