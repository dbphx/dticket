// §7.9 steps 2–4 (W13): token, verify, revocation; plus OFF pass-through and the Redis-down fallbacks.
import { randomUUID } from 'node:crypto';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { createAdmissionGuard, type GuardDeps } from '../src/index.js';
import { admit, deadRedis, k, killableRedis, rejects, reset, seedLive, startEnv, stopEnv, type Env } from './env.js';

let e: Env;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(() => reset(e));

const NO_CACHE = { stateCacheMs: 0, pgStateCacheMs: 0, revocationCacheMs: 0, pgRevocationRefreshMs: 0, redisTimeoutMs: 300 };
const guardOf = (over: Partial<GuardDeps> = {}) =>
  createAdmissionGuard({ redis: e.redis, pg: e.pool, jwksUrl: e.issuer.jwksUrl, apiTaskCount: 1, tuning: NO_CACHE, ...over });
const req = (cid: string, token?: string, via: 'header' | 'cookie' = 'header') => ({
  customerId: cid, url: '/v1/me/orders?x=1',
  headers: via === 'header' && token ? { 'x-admission-token': token } : {},
  cookies: via === 'cookie' && token ? { dt_wr: token } : {},
});

describe('W13: missing / expired / wrong sub / old ep / revoked', () => {
  it('→ ADMISSION_REQUIRED / EXPIRED / INVALID / INVALID / INVALID', async () => {
    const sid = await seedLive(e, { epoch: 7 });
    const g = guardOf();
    const ok = await admit(e, { sessionId: sid });

    const missing = await rejects(() => g(req(ok.cid)), 'ADMISSION_REQUIRED');
    expect(missing.details).toEqual({ queueUrl: `/waiting?return=${encodeURIComponent('/v1/me/orders?x=1')}` });

    const now = Math.floor(Date.now() / 1000);
    const expired = await e.issuer.sign({ sub: ok.cid, ep: 7, jti: ok.jti, iat: now - 1000, nbf: now - 1000, exp: now - 10 });
    await rejects(() => g(req(ok.cid, expired)), 'ADMISSION_EXPIRED');

    await rejects(() => g(req(randomUUID(), ok.token)), 'ADMISSION_INVALID');

    const oldEp = await e.issuer.sign({ sub: ok.cid, ep: 6, jti: ok.jti });
    await rejects(() => g(req(ok.cid, oldEp)), 'ADMISSION_INVALID');

    const byJti = await admit(e, { sessionId: sid });
    await e.redis.set(k.rvJti(byJti.jti), '1', 'EX', 60);
    await rejects(() => g(req(byJti.cid, byJti.token)), 'ADMISSION_INVALID');

    const byCid = await admit(e, { sessionId: sid });
    await e.redis.set(k.rvCid(byCid.cid), '1', 'EX', 60);
    await rejects(() => g(req(byCid.cid, byCid.token)), 'ADMISSION_INVALID');

    // and the valid one passes, from the header or the dt_wr cookie
    await g(req(ok.cid, ok.token));
    const viaCookie = await admit(e, { sessionId: sid });
    await g(req(viaCookie.cid, viaCookie.token, 'cookie'));
  });

  it('bad signature, unknown kid, wrong iss / aud, nbf in the future → ADMISSION_INVALID', async () => {
    await seedLive(e);
    const g = guardOf();
    const cid = randomUUID();
    const now = Math.floor(Date.now() / 1000);
    const bad = [
      await e.issuer.sign({ sub: cid, ep: 7 }, { rogue: true }),
      await e.issuer.sign({ sub: cid, ep: 7 }, { rogue: true, kid: 'nope' }),
      await e.issuer.sign({ sub: cid, ep: 7, iss: 'someone-else' }),
      await e.issuer.sign({ sub: cid, ep: 7, aud: 'dticket' }),
      await e.issuer.sign({ sub: cid, ep: 7, nbf: now + 60 }),
      'not.a.jwt',
    ];
    for (const t of bad) await rejects(() => g(req(cid, t)), 'ADMISSION_INVALID');
  });

  it('exp / nbf have a 5 s leeway', async () => {
    const sid = await seedLive(e);
    const g = guardOf();
    const a = await admit(e, { sessionId: sid });
    const now = Math.floor(Date.now() / 1000);
    await g(req(a.cid, await e.issuer.sign({ sub: a.cid, ep: 7, jti: a.jti, nbf: now + 3, exp: now + 900 })));
    const b = await admit(e, { sessionId: sid });
    await g(req(b.cid, await e.issuer.sign({ sub: b.cid, ep: 7, jti: b.jti, iat: now - 900, nbf: now - 900, exp: now - 2 })));
  });

  it('the header wins over the cookie', async () => {
    const sid = await seedLive(e);
    const g = guardOf();
    const a = await admit(e, { sessionId: sid });
    await g({ customerId: a.cid, headers: { 'x-admission-token': a.token }, cookies: { dt_wr: 'garbage' } });
    await rejects(() => g({ customerId: a.cid, headers: { 'x-admission-token': 'garbage' }, cookies: { dt_wr: a.token } }), 'ADMISSION_INVALID');
  });

  it('a stale admission whose entry moved on to another jti → ADMISSION_INVALID (not a budget error)', async () => {
    const sid = await seedLive(e);
    const g = guardOf();
    const a = await admit(e, { sessionId: sid });
    await e.redis.hset(k.entry(a.cid), 'jti', randomUUID(), 'holdsUsed', '0');
    await rejects(() => g(req(a.cid, a.token)), 'ADMISSION_INVALID');
  });
});

describe('state OFF', () => {
  it('guard passes without a token and without touching valve 2', async () => {
    await seedLive(e, { state: 'OFF' });
    const g = guardOf();
    for (let i = 0; i < 5; i++) await g(req(randomUUID()));
    expect(await e.redis.exists(k.bucket2)).toBe(0);
    const keys = await e.redis.keys(`${k.prefix}stats:*`);
    expect(keys).toEqual([]);
  });

  it('no Redis cfg and no live PG session → passes', async () => {
    await guardOf()(req(randomUUID()));
  });
});

describe('W13: Redis down', () => {
  it('state from PG still gates; valid token passes; PG revocation list still blocks', async () => {
    const sid = await seedLive(e, { epoch: 7 });
    const ok = await admit(e, { sessionId: sid });
    const byCid = await admit(e, { sessionId: sid });
    const byJti = await admit(e, { sessionId: sid });
    await e.pool.query(
      `INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff) VALUES ($1, $2, 'bot', $3)`,
      [sid, byCid.cid, randomUUID()],
    );
    await e.pool.query(`UPDATE waiting_room_admission SET revoked_at = now() WHERE jti = $1`, [byJti.jti]);

    const g = guardOf({ redis: deadRedis() });
    await rejects(() => g(req(ok.cid)), 'ADMISSION_REQUIRED');
    await g(req(ok.cid, ok.token));
    await rejects(() => g(req(byCid.cid, byCid.token)), 'ADMISSION_INVALID');
    await rejects(() => g(req(byJti.cid, byJti.token)), 'ADMISSION_INVALID');
    // ep is checked against the PG session's epoch
    const oldEp = await e.issuer.sign({ sub: ok.cid, ep: 6, jti: ok.jti });
    await rejects(() => g(req(ok.cid, oldEp)), 'ADMISSION_INVALID');
  });

  it('Redis lost mid-sale: last known state keeps gating, admitted buyers continue on the in-process valve', async () => {
    const sid = await seedLive(e, { epoch: 7, holdBudget: 6 });
    const a = await admit(e, { sessionId: sid });
    const redis = await killableRedis(e);
    const g = guardOf({ redis });
    await g(req(a.cid, a.token));
    redis.disconnect();
    await rejects(() => g(req(randomUUID())), 'ADMISSION_REQUIRED');
    const b = await admit(e, { sessionId: sid });
    await g(req(b.cid, b.token));
    // the 3 s spacing still applies in process
    await rejects(() => g(req(b.cid, b.token)), 'HOLD_BUDGET_EXCEEDED');
  });

  it('the in-memory revocation set refreshes from PG every 30 s', async () => {
    const sid = await seedLive(e, { epoch: 7, noRedisCfg: true });
    const a = await admit(e, { sessionId: sid });
    let t = Date.now();
    const g = guardOf({ redis: deadRedis(), clock: () => t, tuning: { ...NO_CACHE, pgRevocationRefreshMs: 30_000 } });
    await g(req(a.cid, a.token));
    await e.pool.query(
      `INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff) VALUES ($1, $2, 'bot', $3)`,
      [sid, a.cid, randomUUID()],
    );
    t += 3_100; // past the 3 s hold spacing, still inside the 30 s revocation refresh
    await g(req(a.cid, a.token));
    t += 30_000;
    await rejects(() => g(req(a.cid, a.token)), 'ADMISSION_INVALID');
  });
});
