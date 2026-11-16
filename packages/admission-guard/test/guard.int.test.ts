// §7.9 steps 2–4 (W13): token, verify, revocation; plus OFF pass-through and the Redis-down fallbacks.
import { randomUUID } from 'node:crypto';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import type { AddressInfo } from 'node:net';
import Fastify from 'fastify';
import { AdmissionVerifier, createAdmissionGuard, type GuardDeps } from '../src/index.js';
import { exportJWK, generateKeyPair, SignJWT } from 'jose';
import { admit, deadRedis, k, killableRedis, rejects, reset, seedLive, startEnv, startIssuer, stopEnv, type Env } from './env.js';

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

const revokeInPg = (sid: string, cid: string) => e.pool.query(
  `INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff) VALUES ($1, $2, 'bot', $3)`,
  [sid, cid, randomUUID()],
);

describe('fix 1: revocation while Redis cannot be trusted (data loss / recovery)', () => {
  it('FLUSHALL, revocation only in PG → the revoked token is ADMISSION_INVALID; an innocent one still passes', async () => {
    const sid = await seedLive(e, { epoch: 7 });
    const bot = await admit(e, { sessionId: sid });
    const ok = await admit(e, { sessionId: sid });
    await revokeInPg(sid, bot.cid);
    await e.redis.flushall(); // Redis is up but empty: no cfg, no boot, no rv:/rvc:, no e:{cid}
    const g = guardOf();
    await rejects(() => g(req(bot.cid, bot.token)), 'ADMISSION_INVALID');
    await g(req(ok.cid, ok.token)); // e:{cid} missing → in-process budget, Redis bucket
  });

  it('cfg RECOVERING (boot present): PG revocation still blocks although rv:/rvc: are not restored yet', async () => {
    const sid = await seedLive(e, { state: 'RECOVERING' });
    const bot = await admit(e, { sessionId: sid });
    await e.pool.query(`UPDATE waiting_room_admission SET revoked_at = now() WHERE jti = $1`, [bot.jti]);
    await rejects(() => guardOf()(req(bot.cid, bot.token)), 'ADMISSION_INVALID');
  });

  it('cfg ACTIVE but boot missing (cfg rewritten before recovery finished): PG revocation still blocks', async () => {
    const sid = await seedLive(e);
    const bot = await admit(e, { sessionId: sid });
    await revokeInPg(sid, bot.cid);
    await e.redis.del(k.boot);
    await rejects(() => guardOf()(req(bot.cid, bot.token)), 'ADMISSION_INVALID');
  });

  it('healthy Redis (boot present, not RECOVERING) trusts rv:/rvc: alone', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    await revokeInPg(sid, a.cid); // PG-only revocation: Redis is authoritative here (admin writes both)
    await guardOf()(req(a.cid, a.token));
  });
});

describe('fix 2: half-restored entries', () => {
  it('RECOVERING: empty entry jti → passes on the in-process budget; another non-empty jti → 503 INVENTORY_BUSY', async () => {
    const sid = await seedLive(e, { state: 'RECOVERING' });
    const g = guardOf();
    const half = await admit(e, { sessionId: sid, entry: { jti: '' } });
    await g(req(half.cid, half.token));
    const moved = await admit(e, { sessionId: sid });
    await e.redis.hset(k.entry(moved.cid), 'jti', randomUUID());
    await rejects(() => g(req(moved.cid, moved.token)), 'INVENTORY_BUSY');
  });

  it('holdBudget from cfg reaches the Lua through the resolved state', async () => {
    const sid = await seedLive(e, { holdBudget: 1 });
    const a = await admit(e, { sessionId: sid, holdsUsed: 1 });
    await rejects(() => guardOf()(req(a.cid, a.token)), 'HOLD_BUDGET_EXCEEDED');
  });
});

describe('fix 3: JWKS last good', () => {
  it('JWKS server down after the first fetch, cache expired → valid token passes, forged one is INVALID', async () => {
    const issuer = await startIssuer();
    const sid = await seedLive(e);
    const g = guardOf({ jwksUrl: issuer.jwksUrl, tuning: { ...NO_CACHE, jwksCacheMaxAgeMs: 50 } });
    const first = await admit(e, { sessionId: sid });
    await g(req(first.cid, await issuer.sign({ sub: first.cid, ep: 7, jti: first.jti })));
    await issuer.server.close();
    await new Promise((r) => setTimeout(r, 120)); // past cacheMaxAge: jose must refetch, and fails
    const a = await admit(e, { sessionId: sid });
    const t0 = Date.now();
    await g(req(a.cid, await issuer.sign({ sub: a.cid, ep: 7, jti: a.jti })));
    const b = await admit(e, { sessionId: sid });
    await g(req(b.cid, await issuer.sign({ sub: b.cid, ep: 7, jti: b.jti })));
    expect(Date.now() - t0).toBeLessThan(2_000);
    const forged = await issuer.sign({ sub: b.cid, ep: 7, jti: b.jti }, { rogue: true });
    await rejects(() => g(req(b.cid, forged)), 'ADMISSION_INVALID');
  });

  it('no JWKS ever fetched and the fetch fails → 503 INVENTORY_BUSY, not INVALID', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const g = guardOf({ jwksUrl: 'http://127.0.0.1:1/wr/v1/.well-known/jwks.json' });
    await rejects(() => g(req(a.cid, a.token)), 'INVENTORY_BUSY');
  });

  it('alg:none and HS256 signed with the public key bytes → ADMISSION_INVALID', async () => {
    const sid = await seedLive(e);
    const a = await admit(e, { sessionId: sid });
    const g = guardOf();
    await g(req(a.cid, a.token)); // JWKS fetched
    const now = Math.floor(Date.now() / 1000);
    const claims = { iss: 'dticket-wr', aud: 'dticket-api', sub: a.cid, jti: a.jti, ep: 7, qid: 'main', seq: 1, iat: now, nbf: now, exp: now + 900 };
    const b64 = (o: object) => Buffer.from(JSON.stringify(o)).toString('base64url');
    const none = `${b64({ alg: 'none', typ: 'JWT' })}.${b64(claims)}.`;
    await rejects(() => g(req(a.cid, none)), 'ADMISSION_INVALID');
    const pubBytes = Buffer.from(e.issuer.publicJwk.x!, 'base64url');
    const hs = await new SignJWT(claims).setProtectedHeader({ alg: 'HS256', kid: 'wra-1' }).sign(pubBytes);
    await rejects(() => g(req(a.cid, hs)), 'ADMISSION_INVALID');
    const hsJson = await new SignJWT(claims).setProtectedHeader({ alg: 'HS256', kid: 'wra-1' })
      .sign(new TextEncoder().encode(JSON.stringify(e.issuer.publicJwk)));
    await rejects(() => g(req(a.cid, hsJson)), 'ADMISSION_INVALID');
  });
});

describe('M3: token errors never pin the verifier to a stale JWKS', () => {
  /** JWKS server whose key set can rotate and which can answer 500 ("down"). */
  async function rotatingIssuer() {
    const pair = async (kid: string) => {
      const { privateKey, publicKey } = await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true });
      return { kid, privateKey, jwk: { ...(await exportJWK(publicKey)), kid, alg: 'EdDSA', use: 'sig' } };
    };
    const keys = [await pair('wra-1')];
    const st = { down: false };
    const server = Fastify();
    server.get('/jwks', async (_req, reply) => (st.down ? reply.code(500).send('down') : { keys: keys.map((x) => x.jwk) }));
    await server.listen({ port: 0, host: '127.0.0.1' });
    const url = `http://127.0.0.1:${(server.server.address() as AddressInfo).port}/jwks`;
    const sign = async (kid: string, header: Record<string, unknown> = {}) => {
      const key = keys.find((x) => x.kid === kid)!;
      const now = Math.floor(Date.now() / 1000);
      return new SignJWT({ ep: 7, qid: 'main', seq: 1 }).setProtectedHeader({ alg: 'EdDSA', kid, ...header })
        .setIssuer('dticket-wr').setAudience('dticket-api').setSubject(randomUUID()).setJti(randomUUID())
        .setIssuedAt(now).setNotBefore(now).setExpirationTime(now + 900)
        // the signer may declare any crit extension; the verifier does not know it
        .sign(key.privateKey, { crit: Object.fromEntries(((header.crit as string[] | undefined) ?? []).map((c) => [c, true])) });
    };
    return { server, url, st, sign, rotate: async (kid: string) => { keys.push(await pair(kid)); } };
  }
  const failedAt = (v: AdmissionVerifier) => (v as unknown as { remoteFailedAt: number }).remoteFailedAt;
  const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

  it('a token with an unknown crit header → ADMISSION_INVALID, and it does not count as a JWKS failure', async () => {
    const iss = await rotatingIssuer();
    try {
      const v = new AdmissionVerifier({ jwksUrl: iss.url });
      await v.verify(await iss.sign('wra-1')); // JWKS fetched
      const before = failedAt(v);
      const crit = await iss.sign('wra-1', { crit: ['x-dticket-unknown'], 'x-dticket-unknown': 1 });
      await rejects(() => v.verify(crit), 'ADMISSION_INVALID');
      expect(failedAt(v)).toBe(before);
    } finally {
      await iss.server.close();
    }
  });

  it('after an earlier JWKS outage, a token with a new kid (key rotation) still verifies', async () => {
    const iss = await rotatingIssuer();
    try {
      const v = new AdmissionVerifier({ jwksUrl: iss.url, jwksCacheMaxAgeMs: 50 });
      await v.verify(await iss.sign('wra-1'));
      iss.st.down = true;
      await sleep(80); // past cacheMaxAge: the refetch gets a 500
      await v.verify(await iss.sign('wra-1')); // passes on the last good set; remoteFailedAt set
      expect(failedAt(v)).toBeGreaterThan(0);
      iss.st.down = false;
      await iss.rotate('wra-2');
      await v.verify(await iss.sign('wra-2')); // within the 5 s backoff: local set misses the kid → remote once
    } finally {
      await iss.server.close();
    }
  });
});
