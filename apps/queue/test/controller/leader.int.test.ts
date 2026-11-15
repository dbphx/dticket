import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { NotLeaderError } from '../../src/redis/store.js';
import { insertSession, makeController, reset, startEnv, stopEnv, type Env } from './helpers.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(async () => {
  vi.restoreAllMocks();
  await reset(e);
});

const until = async (cond: () => Promise<boolean>, timeoutMs: number) => {
  const t0 = Date.now();
  while (!(await cond())) {
    if (Date.now() - t0 > timeoutMs) throw new Error('timeout');
    await new Promise((r) => setTimeout(r, 20));
  }
  return Date.now() - t0;
};
const leader = () => e.r.redis.get(e.h.k.leader);
const serving = async () => Number((await e.r.redis.get(e.h.k.serving)) ?? 0);

describe('leader (§6.1 step 1, §9.2)', () => {
  it('W15: killing leader → second controller takes over within 3s; non-leader advance rejected', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', opensAt: Date.now() - 10_000 });
    await e.h.setIssued(1_000_000);
    const opts = { clock: Date.now, leaderTtlMs: 600, intervalMs: 100 };
    const A = makeController(e, { ...opts, id: 'ctl-A' });
    const B = makeController(e, { ...opts, id: 'ctl-B' });

    A.c.start();
    await until(async () => (await leader()) === 'ctl-A' && (await serving()) > 0, 3_000);
    B.c.start();
    await new Promise((r) => setTimeout(r, 400));
    expect(await leader()).toBe('ctl-A');

    await A.c.stop(); // process dies: no graceful release
    const before = await serving();
    const took = await until(async () => (await leader()) === 'ctl-B', 3_000);
    expect(took).toBeLessThan(3_000);
    await until(async () => (await serving()) > before, 3_000); // B keeps calling numbers

    // A still believes it is leader: its next tick must notice and mutate nothing
    await B.c.stop();
    const frozen = await serving();
    const clock = await e.r.redis.get(e.h.k.activeClock);
    const r = await A.c.tickOnce();
    expect(r.leader).toBe(false);
    expect(await serving()).toBe(frozen);
    expect(await e.r.redis.get(e.h.k.activeClock)).toBe(clock);
    await expect(e.r.store.advance('ctl-A', 10, 1_000, true)).rejects.toBeInstanceOf(NotLeaderError);
    expect(await e.r.store.writeStatus('ctl-A', '{}')).toBe(false);
  }, 15_000);

  it('a non-leader tick mutates nothing', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    await e.r.redis.set(e.h.k.leader, 'someone-else', 'PX', 10_000);
    const hn = makeController(e);
    const r = await hn.c.tickOnce();
    expect(r).toMatchObject({ leader: false, step: 0 });
    expect(await e.r.store.readCfg()).toBeNull();
    expect(await e.r.redis.get(e.h.k.status)).toBeNull();
  });

  it('renews with the configured TTL (PX 3000 by default)', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const hn = makeController(e);
    await hn.c.tickOnce();
    await hn.c.tickOnce();
    const pttl = await e.r.redis.pttl(e.h.k.leader);
    expect(pttl).toBeGreaterThan(2_000);
    expect(pttl).toBeLessThanOrEqual(3_000);
    expect(hn.c.id).toBe('ctl-A');
  });

  it('default id is hostname-pid-random', () => {
    const hn = makeController(e, { id: undefined });
    expect(hn.c.id).toMatch(new RegExp(`-${process.pid}-[0-9a-f]+$`));
  });
});

describe('job ctx (fix round 1, Important #2)', () => {
  it('jobs get the leader id and a signal aborted on lost leadership and on stop()', async () => {
    await insertSession(e.pg.pool, { state: 'PREQUEUE' });
    const hn = makeController(e); // clock = opensAt → opening triggered
    await hn.c.tickOnce();
    const ctx = hn.opening.ctx!;
    expect(ctx.leaderId).toBe('ctl-A');
    expect(ctx.signal.aborted).toBe(false);
    await e.r.redis.set(e.h.k.leader, 'ctl-B', 'PX', 10_000);
    expect((await hn.c.tickOnce()).leader).toBe(false);
    expect(ctx.signal.aborted).toBe(true);

    await e.r.redis.del(e.h.k.leader);
    const hr = makeController(e, { id: 'ctl-R' });
    hr.recovery.need = true;
    await hr.c.tickOnce();
    expect(hr.recovery.ctx?.leaderId).toBe('ctl-R');
    expect(hr.recovery.ctx?.signal.aborted).toBe(false);
    await hr.c.stop();
    expect(hr.recovery.ctx?.signal.aborted).toBe(true);
  });

  it('createController passes an explicit id', async () => {
    const { createController } = await import('../../src/controller/controller.module.js');
    const hn = makeController(e);
    const c = createController({
      redis: e.r.redis, pool: e.pg.pool, metrics: hn.metrics, opening: hn.opening, recovery: hn.recovery, id: 'ctl-X',
    });
    expect(c.id).toBe('ctl-X');
  });
});

describe('loop', () => {
  it('start() after stop() with a tick in flight never runs two loops (Minor #5)', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', opensAt: Date.now() - 10_000 });
    const hn = makeController(e, { clock: Date.now, intervalMs: 50 });
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    const orig = hn.c.tickOnce.bind(hn.c);
    let active = 0;
    let maxActive = 0;
    let calls = 0;
    let first = true;
    vi.spyOn(hn.c, 'tickOnce').mockImplementation(async () => {
      calls++;
      active++;
      maxActive = Math.max(maxActive, active);
      try {
        if (first) { first = false; await gate; }
        return await orig();
      } finally {
        active--;
      }
    });
    hn.c.start();
    await until(async () => calls === 1, 2_000);
    const stopping = hn.c.stop();
    hn.c.start();
    await new Promise((r) => setTimeout(r, 100));
    expect(calls).toBe(1); // the new loop waits for the in-flight tick
    release();
    await stopping;
    calls = 0;
    await new Promise((r) => setTimeout(r, 500));
    await hn.c.stop();
    expect(maxActive).toBe(1);
    expect(calls).toBeGreaterThanOrEqual(5);
    expect(calls).toBeLessThanOrEqual(13); // one loop at 50 ms ≈ 10; two would be ≈ 20
  }, 15_000);

  it('a tick error is logged and counted and never kills the loop; stop() awaits the in-flight tick', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', opensAt: Date.now() - 10_000 });
    await e.h.setIssued(1_000_000);
    vi.spyOn(e.r.store, 'counters').mockRejectedValueOnce(new Error('redis blip'));
    const hn = makeController(e, { clock: Date.now, intervalMs: 50 });
    hn.c.start();
    await until(async () => (await serving()) > 0, 3_000);
    expect(hn.c.errorCount).toBe(1);
    expect(hn.logger.lines.some((l) => l.level === 'error' && /tick/i.test(l.msg))).toBe(true);

    // slow tick in flight while stopping
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    const orig = e.r.store.counters.bind(e.r.store);
    let entered = false;
    vi.spyOn(e.r.store, 'counters').mockImplementation(async () => { entered = true; await gate; return orig(); });
    await until(async () => entered, 2_000);
    let stopped = false;
    const p = hn.c.stop().then(() => { stopped = true; });
    await new Promise((r) => setTimeout(r, 100));
    expect(stopped).toBe(false);
    release();
    await p;
    const after = await serving();
    await new Promise((r) => setTimeout(r, 200));
    expect(await serving()).toBe(after);
  }, 15_000);
});
