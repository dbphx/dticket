// §7.9 steps 5–6 (W14): valve 2 per admission (hold_budget.lua) and global (bucket2), plus the
// in-process fallbacks when Redis is down.
import { randomUUID } from 'node:crypto';
import { Redis } from 'ioredis';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { createAdmissionGuard, HoldValve, RevocationChecker, RevocationUnknownError } from '../src/index.js';
import { admit, deadRedis, FakeClock, k, killableRedis, rejects, reset, seedLive, startEnv, stopEnv, type Env } from './env.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(() => reset(e));

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const entry = (cid: string) => e.redis.hgetall(k.entry(cid));
async function statsSum(field: string): Promise<number> {
  let n = 0;
  for (const key of await e.redis.keys(`${k.prefix}stats:*`)) n += Number((await e.redis.hget(key, field)) ?? 0);
  return n;
}
const valveOf = (o: { redis?: Env['redis']; clock?: FakeClock; apiTaskCount?: number; limits?: { holdBudget: number; holdRate: number } } = {}) =>
  new HoldValve({
    redis: o.redis ?? e.redis, clock: o.clock?.now, apiTaskCount: o.apiTaskCount ?? 1, redisTimeoutMs: 300,
    limits: () => o.limits ?? { holdBudget: 6, holdRate: 150 },
  });

describe('W14: per admission', () => {
  it('one admission, 20 calls in 10 s → ≤ holdBudget successes spaced ≥ 3 s; others HOLD_BUDGET_EXCEEDED', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const g = createAdmissionGuard({ redis: e.redis, pg: e.pool, jwksUrl: e.issuer.jwksUrl, apiTaskCount: 1 });
    const okAt: number[] = [];
    let rejected = 0;
    for (let i = 0; i < 20; i++) {
      try {
        await g({ customerId: a.cid, headers: { 'x-admission-token': a.token }, cookies: {} });
        okAt.push(Date.now());
      } catch (err) {
        expect((err as { code: string }).code).toBe('HOLD_BUDGET_EXCEEDED');
        expect((err as { details: { retryAfterMs: number } }).details.retryAfterMs).toBeGreaterThan(0);
        rejected++;
      }
      await sleep(500);
    }
    expect(okAt.length).toBeGreaterThanOrEqual(3);
    expect(okAt.length).toBeLessThanOrEqual(6);
    expect(okAt.length + rejected).toBe(20);
    for (let i = 1; i < okAt.length; i++) expect(okAt[i]! - okAt[i - 1]!).toBeGreaterThanOrEqual(2_950);
    expect(Number((await entry(a.cid)).holdsUsed)).toBe(okAt.length);
    expect(await statsSum('holds')).toBe(okAt.length);
    expect(await statsSum('hold429')).toBe(rejected);
  }, 30_000);

  it('holdsUsed >= holdBudget → HOLD_BUDGET_EXCEEDED; holdBudget comes from the caller (ARGV)', async () => {
    const sid = await seedLive(e, { holdBudget: 6 });
    const a = await admit(e, { sessionId: sid, holdsUsed: 2 });
    const v = valveOf({ limits: { holdBudget: 3, holdRate: 150 } });
    await v.check(a.cid, a.jti);
    expect(await entry(a.cid)).toMatchObject({ holdsUsed: '3', lastHoldJti: a.jti });
    await e.redis.hdel(k.entry(a.cid), 'lastHoldAt'); // spacing out of the way
    const err = await rejects(() => v.check(a.cid, a.jti), 'HOLD_BUDGET_EXCEEDED');
    expect(err.details).toEqual({ retryAfterMs: null });
    expect((await entry(a.cid)).holdsUsed).toBe('3');
  });

  it('holdBudget defaults to 6 when no limits are given', async () => {
    const sid = await seedLive(e, { holdBudget: 1 });
    const a = await admit(e, { sessionId: sid, holdsUsed: 5 });
    const v = new HoldValve({ redis: e.redis, apiTaskCount: 1, redisTimeoutMs: 300 });
    await v.check(a.cid, a.jti);
    await e.redis.hdel(k.entry(a.cid), 'lastHoldAt');
    await rejects(() => v.check(a.cid, a.jti), 'HOLD_BUDGET_EXCEEDED');
  });

  it('entry with an empty jti (restore_entries before restore_admissions) → in-process budget, not INVALID', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid, entry: { jti: '' } });
    const v = valveOf();
    await v.check(a.cid, a.jti);
    expect((await entry(a.cid)).holdsUsed).toBe('0'); // the half-restored entry is left alone
    await rejects(() => v.check(a.cid, a.jti), 'HOLD_BUDGET_EXCEEDED'); // in-process 3 s spacing
    expect(await statsSum('holds')).toBe(1); // the Redis bucket still counted it
  });

  it('non-empty jti mismatch while RECOVERING → transient INVENTORY_BUSY, outside recovery ADMISSION_INVALID', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const other = randomUUID();
    const busy = await rejects(() => valveOf().check(a.cid, other, { recovering: true }), 'INVENTORY_BUSY');
    expect(busy.details).toEqual({ retryAfterS: 1 });
    await rejects(() => valveOf().check(a.cid, other), 'ADMISSION_INVALID');
  });

  it('a new admission (Task 4 reset holdsUsed, left lastHoldAt) is not held back by the old jti spacing', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const v = valveOf();
    await v.check(a.cid, a.jti);
    // re-admission: redeem.lua writes a new jti and holdsUsed 0 but keeps lastHoldAt / lastHoldJti
    const jti2 = randomUUID();
    await e.redis.hset(k.entry(a.cid), 'jti', jti2, 'holdsUsed', '0');
    await v.check(a.cid, jti2);
    expect(await entry(a.cid)).toMatchObject({ holdsUsed: '1', lastHoldJti: jti2 });
    await rejects(() => v.check(a.cid, jti2), 'HOLD_BUDGET_EXCEEDED');
  });

  it('entry jti ≠ token jti → ADMISSION_INVALID, nothing consumed', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    await rejects(() => valveOf().check(a.cid, randomUUID()), 'ADMISSION_INVALID');
    expect((await entry(a.cid)).holdsUsed).toBe('0');
    expect(await e.redis.exists(k.bucket2)).toBe(0);
  });

  it('hold refreshes the entry TTL', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    await e.redis.expire(k.entry(a.cid), 100);
    await valveOf().check(a.cid, a.jti);
    expect(await e.redis.ttl(k.entry(a.cid))).toBeGreaterThan(3_600);
  });
});

describe('global bucket2', () => {
  it('refills at holdRate/s with capacity holdRate; empty → INVENTORY_BUSY, counted as hold503', async () => {
    const sid = await seedLive(e);
    const v = valveOf({ limits: { holdBudget: 6, holdRate: 5 } });
    // all admissions first, then the 8 checks at once: slow setup between checks must not refill the bucket
    const adms = [];
    for (let i = 0; i < 8; i++) adms.push(await admit(e, { sessionId: sid }));
    const results = await Promise.all(adms.map((a) => v.check(a.cid, a.jti).then(() => 'OK', (err: { code: string }) => err.code)));
    expect(results.filter((r) => r === 'OK')).toHaveLength(5);
    expect(results.filter((r) => r === 'INVENTORY_BUSY')).toHaveLength(3);
    expect(await statsSum('hold503')).toBe(3);
    await sleep(450); // 5/s → 2 tokens back
    const later = await admit(e, { sessionId: sid });
    await v.check(later.cid, later.jti);
  });

  it('a 503 does not burn the customer budget (global check runs before holdsUsed++)', async () => {
    const sid = await seedLive(e);
    const filler = await admit(e, { sessionId: sid });
    const v = valveOf({ limits: { holdBudget: 6, holdRate: 1 } });
    await v.check(filler.cid, filler.jti); // bucket now empty
    const a = await admit(e, { sessionId: sid });
    await rejects(() => v.check(a.cid, a.jti), 'INVENTORY_BUSY');
    const after = await entry(a.cid);
    expect(after.holdsUsed).toBe('0');
    expect(after.lastHoldAt).toBeUndefined();
    await sleep(1_050);
    await v.check(a.cid, a.jti); // no 3 s spacing either: the 503 left no lastHoldAt
    expect((await entry(a.cid)).holdsUsed).toBe('1');
  });

  it('a 429 does not take a global token', async () => {
    const sid = await seedLive(e);
    const limits = { holdBudget: 6, holdRate: 1 };
    const a = await admit(e, { sessionId: sid, holdsUsed: 6 });
    await rejects(() => valveOf({ limits }).check(a.cid, a.jti), 'HOLD_BUDGET_EXCEEDED');
    const b = await admit(e, { sessionId: sid });
    await valveOf({ limits }).check(b.cid, b.jti);
  });

  it('missing e:{sub} (Redis lost the entry) → in-process budget, still under the Redis bucket', async () => {
    const sid = await seedLive(e);
    const v = valveOf({ limits: { holdBudget: 6, holdRate: 1 } });
    const cid = randomUUID();
    const jti = randomUUID();
    await v.check(cid, jti);
    expect(await e.redis.exists(k.entry(cid))).toBe(0); // never creates a partial entry
    await rejects(() => v.check(cid, jti), 'HOLD_BUDGET_EXCEEDED'); // in-process 3 s spacing
    const other = await admit(e, { sessionId: sid });
    await rejects(() => v.check(other.cid, other.jti), 'INVENTORY_BUSY'); // the Redis bucket counted it
  });
});

describe('Redis down: in-process valve', () => {
  it('budget per jti: holdBudget successes, 3 s spacing, each jti its own budget', async () => {
    const clock = new FakeClock();
    const v = valveOf({ redis: deadRedis(), clock, limits: { holdBudget: 3, holdRate: 1_000 } });
    const jti = randomUUID();
    await v.check('c1', jti);
    const r = await rejects(() => v.check('c1', jti), 'HOLD_BUDGET_EXCEEDED');
    expect(r.details).toEqual({ retryAfterMs: 3_000 });
    clock.add(3_000);
    await v.check('c1', jti);
    clock.add(3_000);
    await v.check('c1', jti);
    clock.add(3_000);
    expect((await rejects(() => v.check('c1', jti), 'HOLD_BUDGET_EXCEEDED')).details).toEqual({ retryAfterMs: null });
    await v.check('c1', randomUUID());
  });

  it('global: holdRate / apiTaskCount per task; a local 503 burns no budget', async () => {
    const clock = new FakeClock();
    const v = valveOf({ redis: deadRedis(), clock, apiTaskCount: 4, limits: { holdBudget: 6, holdRate: 20 } });
    const res: string[] = [];
    for (let i = 0; i < 8; i++) res.push(await v.check(`c${i}`, `j${i}`).then(() => 'OK', (err: { code: string }) => err.code));
    expect(res.filter((x) => x === 'OK')).toHaveLength(5);
    expect(res.filter((x) => x === 'INVENTORY_BUSY')).toHaveLength(3);
    clock.add(200); // 5/s → one token back
    await v.check('c7', 'j7'); // j7 got a 503 before: no spacing, no budget spent
    await rejects(() => v.check('c6', 'j6'), 'INVENTORY_BUSY');
  });
});

describe('M2: slow Redis is not "Redis down"', () => {
  const CMD = 'wrGuardHoldBudget2';
  /** A connected (status 'ready') client whose hold Lua / MGET answer only after `delayMs`. */
  async function slowRedis(delayMs: number): Promise<Env['redis'] & { slow: boolean }> {
    const r = new Redis(e.redisSvc.url) as unknown as Env['redis'] & { slow: boolean } & Record<string, (...a: unknown[]) => Promise<unknown>>;
    await new Promise((resolve) => r.once('ready', resolve));
    r.slow = true;
    const wrap = (name: string) => {
      const orig = (r[name] as (...a: unknown[]) => Promise<unknown>).bind(r);
      r[name] = async (...a: unknown[]) => { if (r.slow) await sleep(delayMs); return orig(...a); };
    };
    if (typeof r[CMD] !== 'function') new HoldValve({ redis: r, apiTaskCount: 1 }); // defines the command
    wrap(CMD);
    wrap('mget');
    slowClients.push(r);
    return r;
  }
  const slowClients: { disconnect(): void }[] = [];
  afterEach(() => { for (const c of slowClients.splice(0)) c.disconnect(); });
  const localState = (v: HoldValve) => v as unknown as { bucket: unknown; local: { size: number } };

  it('ready but slow (Lua 300 ms, timeout 100 ms) → 503 INVENTORY_BUSY; the in-process valve is untouched', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const r = await slowRedis(300);
    const v = new HoldValve({ redis: r, apiTaskCount: 1, redisTimeoutMs: 100, limits: () => ({ holdBudget: 6, holdRate: 150 }) });
    const err = await rejects(() => v.check(a.cid, a.jti), 'INVENTORY_BUSY');
    expect(err.details).toEqual({ retryAfterS: 1 });
    expect(localState(v).bucket).toBeNull();
    expect(localState(v).local.size).toBe(0);
  });

  it('5 slow failures within 2 s open the breaker: the next check runs in process', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const r = await slowRedis(300);
    const v = new HoldValve({ redis: r, apiTaskCount: 1, redisTimeoutMs: 50, limits: () => ({ holdBudget: 6, holdRate: 150 }) });
    for (let i = 0; i < 4; i++) await rejects(() => v.check(a.cid, a.jti), 'INVENTORY_BUSY');
    expect(localState(v).bucket).toBeNull();
    await v.check(a.cid, a.jti); // 5th failure opens the breaker → in-process valve
    expect(localState(v).bucket).not.toBeNull();
  });

  it('connection gone (status end) → in-process fallback is still used', async () => {
    const r = await killableRedis(e);
    const v = new HoldValve({ redis: r, apiTaskCount: 1, redisTimeoutMs: 100, limits: () => ({ holdBudget: 6, holdRate: 150 }) });
    r.disconnect();
    await sleep(20);
    expect(r.status).toBe('end');
    await v.check('c1', randomUUID());
    expect(localState(v).bucket).not.toBeNull();
  });

  it('revocation: slow Redis uses the PG list only while it is < 5 s old, else fails closed', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const clock = new FakeClock();
    const r = await slowRedis(300);
    const rc = new RevocationChecker({ redis: r, pg: e.pool, clock: clock.now, cacheMs: 0, redisTimeoutMs: 100 });
    // no PG list yet → unknown (503), even though PG is reachable: never a list up to 30 s stale
    await expect(rc.isRevoked(a.jti, a.cid, sid)).rejects.toBeInstanceOf(RevocationUnknownError);
    r.slow = false;
    expect(await rc.isRevoked(a.jti, a.cid, sid, { pgAuthoritative: true })).toBe(false); // loads the PG list
    r.slow = true;
    clock.add(4_000);
    expect(await rc.isRevoked(a.jti, a.cid, sid)).toBe(false); // list 4 s old: used
    clock.add(2_000);
    await expect(rc.isRevoked(a.jti, a.cid, sid)).rejects.toBeInstanceOf(RevocationUnknownError);
  });
});
