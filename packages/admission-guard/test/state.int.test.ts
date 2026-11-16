// §7.9 step 1: StateResolver. One test per branch; it must never answer OFF when it cannot be sure.
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { Pool } from 'pg';
import { StateResolver } from '../src/index.js';
import { deadRedis, FakeClock, k, killableRedis, reset, seedLive, startEnv, stopEnv, type Env } from './env.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(() => reset(e));

const deadPg = () => new Pool({ connectionString: 'postgres://x:y@127.0.0.1:1/none', connectionTimeoutMillis: 300 });

function resolver(o: { redis?: Env['redis']; pg?: Pool; clock?: FakeClock } = {}) {
  const clock = o.clock ?? new FakeClock();
  return { clock, s: new StateResolver({ redis: o.redis ?? e.redis, pg: o.pg ?? e.pool, clock: clock.now, redisTimeoutMs: 300 }) };
}

describe('Redis reachable', () => {
  it('cfg ACTIVE → ACTIVE with the cfg epoch and hold parameters', async () => {
    await seedLive(e, { epoch: 9, holdBudget: 4, holdRate: 80 });
    const { s } = resolver();
    expect(await s.state()).toBe('ACTIVE');
    expect(await s.snapshot()).toMatchObject({ state: 'ACTIVE', epoch: 9, holdBudget: 4, holdRate: 80, source: 'redis' });
  });

  it('cfg OFF → OFF (the only Redis-side way to get OFF)', async () => {
    await seedLive(e, { state: 'OFF' });
    expect(await resolver().s.state()).toBe('OFF');
  });

  it('caches the cfg state for 1 s in process', async () => {
    await seedLive(e);
    const { s, clock } = resolver();
    expect(await s.state()).toBe('ACTIVE');
    await e.redis.hset(k.cfg, 'state', 'OFF');
    clock.add(900);
    expect(await s.state()).toBe('ACTIVE');
    clock.add(200);
    expect(await s.state()).toBe('OFF');
  });

  it('cfg missing while PG has a live session past prequeue_at → gated (ACTIVE), epoch from PG', async () => {
    await seedLive(e, { noRedisCfg: true, epoch: 12, pgState: 'PREQUEUE' });
    expect(await resolver().s.snapshot()).toMatchObject({ state: 'ACTIVE', epoch: 12, source: 'pg' });
  });

  it('cfg missing and PG has no live session (none / ENDED / prequeue_at in the future) → OFF', async () => {
    expect(await resolver().s.state()).toBe('OFF');
    await seedLive(e, { noRedisCfg: true, pgState: 'ENDED' });
    expect(await resolver().s.state()).toBe('OFF');
    await seedLive(e, { noRedisCfg: true, epoch: 8, pgState: 'SCHEDULED', prequeueAt: new Date(Date.now() + 3_600_000) });
    expect(await resolver().s.state()).toBe('OFF');
  });

  it('cfg missing and PG unreachable → gated, never OFF', async () => {
    const pg = deadPg();
    try {
      expect(await resolver({ pg }).s.state()).not.toBe('OFF');
    } finally { await pg.end(); }
  });
});

describe('Redis unreachable', () => {
  it('after a successful read: keeps the last gated state past the 1 s cache', async () => {
    await seedLive(e, { epoch: 7 });
    const redis = await killableRedis(e);
    const { s, clock } = resolver({ redis });
    expect(await s.state()).toBe('ACTIVE');
    redis.disconnect();
    // even if the session ends in PG, a gated last-known state is kept while Redis is down
    await e.pool.query(`UPDATE waiting_room_session SET state = 'ENDED'`);
    clock.add(5_000);
    expect(await s.snapshot()).toMatchObject({ state: 'ACTIVE', epoch: 7, source: 'last' });
  });

  it('after a successful read of OFF: only OFF again if PG confirms there is no live session', async () => {
    await seedLive(e, { state: 'OFF' });
    const redis = await killableRedis(e);
    const { s, clock } = resolver({ redis });
    expect(await s.state()).toBe('OFF');
    redis.disconnect();
    clock.add(1_100);
    expect(await s.state()).toBe('ACTIVE'); // PG still has the live session seeded above
    await e.pool.query(`UPDATE waiting_room_session SET state = 'ENDED'`);
    clock.add(5_100);
    expect(await s.state()).toBe('OFF');
  });

  it('never read cfg + live PG session → ACTIVE; the PG answer is cached for 5 s', async () => {
    await seedLive(e, { noRedisCfg: true, epoch: 21 });
    const redis = deadRedis();
    const { s, clock } = resolver({ redis });
    expect(await s.snapshot()).toMatchObject({ state: 'ACTIVE', epoch: 21, source: 'pg' });
    await e.pool.query(`UPDATE waiting_room_session SET state = 'ENDED'`);
    clock.add(4_900);
    expect(await s.state()).toBe('ACTIVE'); // PG answer still cached
    clock.add(1_100); // past both the 1 s state cache and the 5 s PG cache
    expect(await s.state()).toBe('OFF');
  });

  it('never read cfg + no live PG session → OFF', async () => {
    const { s } = resolver({ redis: deadRedis() });
    expect(await s.state()).toBe('OFF');
  });

  it('never read cfg + PG unreachable → gated, never OFF', async () => {
    const pg = deadPg();
    try {
      const snap = await resolver({ redis: deadRedis(), pg }).s.snapshot();
      expect(snap.state).not.toBe('OFF');
      expect(snap).toMatchObject({ source: 'unknown', epoch: null });
    } finally { await pg.end(); }
  });

  it('while Redis is down the epoch comes from the PG live session (5 s cache)', async () => {
    await seedLive(e, { epoch: 7 });
    const redis = await killableRedis(e);
    const { s, clock } = resolver({ redis });
    await s.state();
    redis.disconnect();
    await e.pool.query(`UPDATE waiting_room_session SET epoch = 8`);
    clock.add(1_100);
    expect((await s.snapshot()).epoch).toBe(8);
  });
});
