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

describe('loop', () => {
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
