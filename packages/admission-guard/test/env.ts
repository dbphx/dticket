// Shared setup for admission-guard int tests: real Redis + PG (testkit), and an in-process "queue"
// JWKS server whose key signs admission tokens exactly like apps/queue's AdmissionSigner (§5.2).
import { randomUUID } from 'node:crypto';
import type { AddressInfo } from 'node:net';
import Fastify, { type FastifyInstance } from 'fastify';
import { exportJWK, generateKeyPair, importJWK, SignJWT, type JWK } from 'jose';
import { Redis } from 'ioredis';
import { Pool } from 'pg';
import { migrate } from '@dticket/db';
import { startPg, startRedis, type TestService } from '@dticket/testkit';
import { wrKeys } from '@dticket/wr-core';

export const k = wrKeys('main');
export const MIN = 60_000;

export interface Claims {
  sub: string; ep: number; jti?: string; seq?: number; iat?: number; nbf?: number; exp?: number;
  iss?: string; aud?: string; qid?: string;
}

export interface Issuer {
  server: FastifyInstance;
  jwksUrl: string;
  publicJwk: JWK;
  sign(c: Claims, o?: { rogue?: boolean; kid?: string }): Promise<string>;
}

async function keyPair(): Promise<JWK> {
  return exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);
}

export async function startIssuer(): Promise<Issuer> {
  const priv = await keyPair();
  const rogue = await keyPair();
  const { d: _d, ...pub } = priv;
  void _d;
  const key = await importJWK(priv, 'EdDSA');
  const rogueKey = await importJWK(rogue, 'EdDSA');
  const server = Fastify();
  server.get('/wr/v1/.well-known/jwks.json', async () => ({ keys: [{ ...pub, kid: 'wra-1', alg: 'EdDSA', use: 'sig' }] }));
  await server.listen({ port: 0, host: '127.0.0.1' });
  const port = (server.server.address() as AddressInfo).port;
  return {
    server,
    publicJwk: { ...pub, kid: 'wra-1', alg: 'EdDSA', use: 'sig' },
    jwksUrl: `http://127.0.0.1:${port}/wr/v1/.well-known/jwks.json`,
    async sign(c, o = {}) {
      const now = Math.floor(Date.now() / 1000);
      return new SignJWT({ qid: c.qid ?? 'main', ep: c.ep, seq: c.seq ?? 1 })
        .setProtectedHeader({ alg: 'EdDSA', kid: o.kid ?? 'wra-1' })
        .setIssuer(c.iss ?? 'dticket-wr').setAudience(c.aud ?? 'dticket-api')
        .setSubject(c.sub).setJti(c.jti ?? randomUUID())
        .setIssuedAt(c.iat ?? now).setNotBefore(c.nbf ?? now).setExpirationTime(c.exp ?? now + 900)
        .sign(o.rogue ? rogueKey : key);
    },
  };
}

export interface Env {
  redisSvc: TestService;
  pgSvc: TestService;
  redis: Redis;
  pool: Pool;
  issuer: Issuer;
}

export async function startEnv(): Promise<Env> {
  const [redisSvc, pgSvc, issuer] = await Promise.all([startRedis(), startPg(), startIssuer()]);
  await migrate(pgSvc.url);
  return { redisSvc, pgSvc, redis: new Redis(redisSvc.url), pool: new Pool({ connectionString: pgSvc.url }), issuer };
}

export async function stopEnv(e: Env | undefined): Promise<void> {
  if (!e) return;
  e.redis.disconnect();
  await e.pool.end();
  await e.issuer.server.close();
  await Promise.all([e.redisSvc.stop(), e.pgSvc.stop()]);
}

/** A client that fails fast once disconnected (no offline queue, no reconnect): "Redis is down". */
export async function killableRedis(e: Env): Promise<Redis> {
  const r = new Redis(e.redisSvc.url, { enableOfflineQueue: false, maxRetriesPerRequest: 0, retryStrategy: () => null });
  r.on('error', () => {});
  await new Promise((resolve) => r.once('ready', resolve));
  return r;
}

/** A client pointed at a closed port: Redis was never reachable for this process. */
export function deadRedis(): Redis {
  const r = new Redis('redis://127.0.0.1:1', {
    lazyConnect: true, enableOfflineQueue: false, maxRetriesPerRequest: 0, retryStrategy: () => null,
  });
  r.on('error', () => {});
  return r;
}

export async function reset(e: Env): Promise<void> {
  await e.redis.flushdb();
  await e.pool.query(`TRUNCATE waiting_room_ticket, waiting_room_admission, waiting_room_revocation,
    waiting_room_session CASCADE`);
}

export interface LiveOpts {
  epoch?: number; state?: string; holdBudget?: number; holdRate?: number;
  /** PG only: no Redis cfg. */ noRedisCfg?: boolean; pgState?: string; prequeueAt?: Date;
}

/** PG session (+ Redis cfg unless noRedisCfg). Returns the session id. */
export async function seedLive(e: Env, o: LiveOpts = {}): Promise<string> {
  const id = randomUUID();
  const epoch = o.epoch ?? 7;
  const prequeueAt = o.prequeueAt ?? new Date(Date.now() - 20 * MIN);
  await e.pool.query(
    `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, hold_rate, hold_budget, created_by)
     VALUES ($1, 'main', $2, $3, $4, $5, 70, $6, $7, $8)`,
    [id, epoch, o.pgState ?? 'ACTIVE', prequeueAt, new Date(prequeueAt.getTime() + 15 * MIN),
      o.holdRate ?? 150, o.holdBudget ?? 6, randomUUID()],
  );
  if (!o.noRedisCfg) {
    await e.redis.set(k.boot, 'test-boot');
    await e.redis.hset(k.cfg, {
      state: o.state ?? 'ACTIVE', epoch: String(epoch), sessionId: id, gen: '1', version: '1',
      holdRate: String(o.holdRate ?? 150), holdBudget: String(o.holdBudget ?? 6),
    });
  }
  return id;
}

/** e:{cid} ADMITTED with `jti` (+ a waiting_room_admission row), and a matching admission token. */
export async function admit(
  e: Env, o: { sessionId: string; epoch?: number; cid?: string; jti?: string; holdsUsed?: number; entry?: Record<string, string> },
): Promise<{ cid: string; jti: string; token: string }> {
  const cid = o.cid ?? randomUUID();
  const jti = o.jti ?? randomUUID();
  const exp = Math.floor(Date.now() / 1000) + 900;
  await e.redis.hset(k.entry(cid), {
    seq: '1', status: 'ADMITTED', firstTryAt: '', jti, admExp: String(exp * 1000), admJwt: '',
    holdsUsed: String(o.holdsUsed ?? 0), ...o.entry,
  });
  await e.redis.expire(k.entry(cid), 86_400);
  const token = await e.issuer.sign({ sub: cid, ep: o.epoch ?? 7, jti, exp });
  await e.pool.query(
    `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
     VALUES ($1, $2, $3, $4, 'wra-1', $5, now(), to_timestamp($6))`,
    [jti, o.sessionId, cid, Math.floor(Math.random() * 1e9), token, exp],
  );
  return { cid, jti, token };
}

export class FakeClock {
  constructor(public t = Date.now()) {}
  now = () => this.t;
  add(ms: number) { this.t += ms; }
}

/** Runs `fn`, expects a WrError with `code`; returns it. */
export async function rejects(fn: () => Promise<unknown>, code: string): Promise<{ code: string; details?: Record<string, unknown> }> {
  try {
    await fn();
  } catch (err) {
    const x = err as { code?: string; details?: Record<string, unknown> };
    if (x.code !== code) throw new Error(`expected ${code}, got ${x.code ?? String(err)}`);
    return x as { code: string; details?: Record<string, unknown> };
  }
  throw new Error(`expected ${code}, but it passed`);
}
