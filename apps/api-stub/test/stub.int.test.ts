// apps/api-stub: POST /v1/me/orders behind identity auth + AdmissionGuard (§7.9), GET ungated, W14 over HTTP.
import { randomUUID } from 'node:crypto';
import type { AddressInfo } from 'node:net';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import Fastify, { type FastifyInstance } from 'fastify';
import { exportJWK, generateKeyPair, importJWK, SignJWT } from 'jose';
import { Redis } from 'ioredis';
import { Pool } from 'pg';
import { validate as isUuid, version as uuidVersion } from 'uuid';
import { buildMockIdentity } from '@dticket/mock-identity';
import { migrate } from '@dticket/db';
import { startPg, startRedis, type TestService } from '@dticket/testkit';
import { wrKeys } from '@dticket/wr-core';
import { createAdmissionGuard } from '@dticket/admission-guard';
import { buildApiStub } from '../src/main.js';

const k = wrKeys('main');

let redisSvc: TestService;
let pgSvc: TestService;
let redis: Redis;
let pool: Pool;
let identity: Awaited<ReturnType<typeof buildMockIdentity>>;
let identityJwks: string;
let queueJwks: FastifyInstance;
let wrJwksUrl: string;
let sign: (sub: string, jti: string, ep?: number) => Promise<string>;
let app: FastifyInstance;

beforeAll(async () => {
  [redisSvc, pgSvc] = await Promise.all([startRedis(), startPg()]);
  await migrate(pgSvc.url);
  redis = new Redis(redisSvc.url);
  pool = new Pool({ connectionString: pgSvc.url, max: 20 });
  identity = await buildMockIdentity();
  await identity.listen({ port: 0, host: '127.0.0.1' });
  identityJwks = `http://127.0.0.1:${(identity.server.address() as AddressInfo).port}/.well-known/jwks.json`;

  const priv = await exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);
  const { d: _d, ...pub } = priv;
  void _d;
  const key = await importJWK(priv, 'EdDSA');
  queueJwks = Fastify();
  queueJwks.get('/wr/v1/.well-known/jwks.json', async () => ({ keys: [{ ...pub, kid: 'wra-1', alg: 'EdDSA', use: 'sig' }] }));
  await queueJwks.listen({ port: 0, host: '127.0.0.1' });
  wrJwksUrl = `http://127.0.0.1:${(queueJwks.server.address() as AddressInfo).port}/wr/v1/.well-known/jwks.json`;
  sign = (sub, jti, ep = 7) => {
    const now = Math.floor(Date.now() / 1000);
    return new SignJWT({ qid: 'main', ep, seq: 1 }).setProtectedHeader({ alg: 'EdDSA', kid: 'wra-1' })
      .setIssuer('dticket-wr').setAudience('dticket-api').setSubject(sub).setJti(jti)
      .setIssuedAt(now).setNotBefore(now).setExpirationTime(now + 900).sign(key);
  };
}, 180_000);

afterAll(async () => {
  redis?.disconnect();
  await pool?.end();
  await identity?.close();
  await queueJwks?.close();
  await Promise.all([redisSvc?.stop(), pgSvc?.stop()]);
});

beforeEach(async () => {
  await redis.flushdb();
  await pool.query('TRUNCATE waiting_room_admission, waiting_room_revocation, waiting_room_session CASCADE');
  const guard = createAdmissionGuard({ redis, pg: pool, jwksUrl: wrJwksUrl, apiTaskCount: 1 });
  app = await buildApiStub({ guard, identityJwksUrl: identityJwks });
});
afterEach(() => app?.close());

async function seedCfg(o: { state?: string; holdRate?: number } = {}) {
  await redis.set(k.boot, 'test-boot');
  await redis.hset(k.cfg, { state: o.state ?? 'ACTIVE', epoch: '7', sessionId: randomUUID(), holdRate: String(o.holdRate ?? 150), holdBudget: '6' });
}
async function buyer(cid = randomUUID()) {
  const r = await identity.inject({ method: 'POST', url: '/dev/token', payload: { customerId: cid } });
  return { cid, auth: `Bearer ${(r.json() as { accessToken: string }).accessToken}` };
}
async function admitted() {
  const b = await buyer();
  const jti = randomUUID();
  await redis.hset(k.entry(b.cid), { status: 'ADMITTED', jti, holdsUsed: '0', seq: '1' });
  return { ...b, jti, token: await sign(b.cid, jti) };
}
const order = (headers: Record<string, string>) => app.inject({ method: 'POST', url: '/v1/me/orders', headers, payload: {} });

describe('api-stub', () => {
  it('GET /v1/me/orders/:id is not gated', async () => {
    await seedCfg();
    const b = await buyer();
    const id = randomUUID();
    const r = await app.inject({ method: 'GET', url: `/v1/me/orders/${id}`, headers: { authorization: b.auth } });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toEqual({ orderId: id, status: 'PENDING_PAYMENT' });
  });

  it('POST without a valid bearer → 401 UNAUTHENTICATED', async () => {
    await seedCfg();
    for (const h of [{}, { authorization: 'Bearer nope' }] as Record<string, string>[]) {
      const r = await order(h);
      expect(r.statusCode).toBe(401);
      expect(r.json().error.code).toBe('UNAUTHENTICATED');
    }
  });

  it('POST without admission while gated → 403 ADMISSION_REQUIRED in the {error:{code,message,details}} format', async () => {
    await seedCfg();
    const b = await buyer();
    const r = await order({ authorization: b.auth });
    expect(r.statusCode).toBe(403);
    expect(r.json()).toEqual({
      error: { code: 'ADMISSION_REQUIRED', message: expect.any(String), details: { queueUrl: '/waiting?return=%2Fv1%2Fme%2Forders' } },
    });
  });

  it('POST with an admission (header or dt_wr cookie) → 201 {orderId: uuidv7, status: PENDING_PAYMENT}', async () => {
    await seedCfg();
    const a = await admitted();
    const r = await order({ authorization: a.auth, 'x-admission-token': a.token });
    expect(r.statusCode, r.body).toBe(201);
    const body = r.json() as { orderId: string; status: string };
    expect(body.status).toBe('PENDING_PAYMENT');
    expect(isUuid(body.orderId) && uuidVersion(body.orderId)).toBe(7);
    const c = await admitted();
    expect((await order({ authorization: c.auth, cookie: `foo=1; dt_wr=${c.token}` })).statusCode).toBe(201);
  });

  it('another buyer\'s admission → 403 ADMISSION_INVALID', async () => {
    await seedCfg();
    const a = await admitted();
    const other = await buyer();
    const r = await order({ authorization: other.auth, 'x-admission-token': a.token });
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('ADMISSION_INVALID');
  });

  it('second hold within 3 s → 429 HOLD_BUDGET_EXCEEDED with Retry-After', async () => {
    await seedCfg();
    const a = await admitted();
    const h = { authorization: a.auth, 'x-admission-token': a.token };
    expect((await order(h)).statusCode).toBe(201);
    const r = await order(h);
    expect(r.statusCode).toBe(429);
    expect(r.json().error.code).toBe('HOLD_BUDGET_EXCEEDED');
    expect(Number(r.headers['retry-after'])).toBeGreaterThanOrEqual(1);
  });

  it('state OFF → 201 without admission', async () => {
    await seedCfg({ state: 'OFF' });
    const b = await buyer();
    expect((await order({ authorization: b.auth })).statusCode).toBe(201);
  });

  it('W14: 1000 admissions concurrently → successes bounded by holdRate; excess 503 INVENTORY_BUSY, Retry-After: 1', async () => {
    const holdRate = 150;
    await seedCfg({ holdRate });
    const buyers = await Promise.all(Array.from({ length: 1000 }, () => admitted()));
    const t0 = Date.now();
    const res = await Promise.all(buyers.map((a) => order({ authorization: a.auth, 'x-admission-token': a.token })));
    const elapsedS = (Date.now() - t0) / 1000;
    const ok = res.filter((r) => r.statusCode === 201);
    const busy = res.filter((r) => r.statusCode === 503);
    expect(ok.length + busy.length).toBe(1000);
    // token bucket: capacity holdRate, refill holdRate/s → at most holdRate + holdRate × elapsed
    expect(ok.length).toBeGreaterThanOrEqual(holdRate);
    expect(ok.length).toBeLessThanOrEqual(holdRate + Math.ceil(holdRate * elapsedS));
    for (const r of busy) {
      expect(r.headers['retry-after']).toBe('1');
      expect(r.json().error.code).toBe('INVENTORY_BUSY');
    }
    // every second's stats stay within the bucket bound too; counters feed /live (wr_hold_global_503)
    let holds = 0;
    let hold503 = 0;
    for (const key of await redis.keys(`${k.prefix}stats:*`)) {
      const s = await redis.hgetall(key);
      expect(Number(s.holds ?? 0)).toBeLessThanOrEqual(2 * holdRate);
      holds += Number(s.holds ?? 0);
      hold503 += Number(s.hold503 ?? 0);
    }
    expect(holds).toBe(ok.length);
    expect(hold503).toBe(busy.length);
    // a 503 burned nobody's budget
    const firstBusy = buyers[res.findIndex((r) => r.statusCode === 503)]!;
    expect(await redis.hget(k.entry(firstBusy.cid), 'holdsUsed')).toBe('0');
  }, 60_000);
});
