// Stand-in for the real orders API (spec 02) so the waiting room can be exercised end to end:
// POST /v1/me/orders is the only route behind the AdmissionGuard (spec 06 §7.9 scope).
import { fileURLToPath } from 'node:url';
import Fastify, { type FastifyReply, type FastifyRequest } from 'fastify';
import { createRemoteJWKSet, jwtVerify } from 'jose';
import { Redis } from 'ioredis';
import { Pool } from 'pg';
import { v7 as uuidv7 } from 'uuid';
import { admissionPreHandler, createAdmissionGuard, type GuardRequest } from '@dticket/admission-guard';

declare module 'fastify' {
  interface FastifyRequest { customerId: string }
}

export interface ApiStubDeps {
  guard: (req: GuardRequest) => Promise<void>;
  /** Buyer access tokens (tools/mock-identity in dev). */
  identityJwksUrl: string;
  identityIssuer?: string;
  identityAudience?: string;
  /** Fastify logger: true = info (every request), or a level (LOG_LEVEL, e.g. the load test's `warn`). */
  logger?: boolean | { level: string };
}

const errorBody = (code: string, message: string, details: object = {}) => ({ error: { code, message, details } });

export async function buildApiStub(d: ApiStubDeps) {
  const jwks = createRemoteJWKSet(new URL(d.identityJwksUrl));
  const app = Fastify({ logger: d.logger ?? false });
  app.decorateRequest('customerId', '');

  const authenticate = async (req: FastifyRequest, reply: FastifyReply) => {
    const h = req.headers.authorization;
    const token = h?.startsWith('Bearer ') ? h.slice(7).trim() : '';
    try {
      if (!token) throw new Error('missing bearer');
      const { payload } = await jwtVerify(token, jwks, {
        algorithms: ['EdDSA'], issuer: d.identityIssuer ?? 'mock-identity', audience: d.identityAudience ?? 'dticket',
      });
      if (typeof payload.sub !== 'string' || !payload.sub) throw new Error('no sub');
      req.customerId = payload.sub;
    } catch {
      return reply.code(401).send(errorBody('UNAUTHENTICATED', 'Authentication required.'));
    }
  };

  app.setErrorHandler((err: { statusCode?: number; message?: string }, req, reply) => {
    req.log.error({ err }, 'unhandled');
    const status = err.statusCode && err.statusCode < 500 ? err.statusCode : 500;
    reply.code(status).send(errorBody(status === 500 ? 'INTERNAL' : 'BAD_REQUEST', status === 500 ? 'Internal error.' : String(err.message)));
  });

  // §7.9: the only gated route
  app.post('/v1/me/orders', {
    preHandler: [authenticate, admissionPreHandler(d.guard, (req: FastifyRequest) => req.customerId)],
  }, async (_req, reply) => reply.code(201).send({ orderId: uuidv7(), status: 'PENDING_PAYMENT' }));

  // viewing (and paying / cancelling) an order is never gated
  app.get<{ Params: { id: string } }>('/v1/me/orders/:id', { preHandler: authenticate },
    async (req) => ({ orderId: req.params.id, status: 'PENDING_PAYMENT' }));

  return app;
}

async function run() {
  const env = process.env;
  // no offline queue: while Redis is down commands fail at once and the guard takes its fallbacks (§7.9)
  const redis = new Redis(env.REDIS_URL ?? 'redis://localhost:6379', { maxRetriesPerRequest: 1, enableOfflineQueue: false });
  redis.on('error', (err) => console.error('[api-stub] redis', err.message));
  const pg = new Pool({
    connectionString: env.DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5432/dticket',
    connectionTimeoutMillis: 1_000, query_timeout: 2_000,
  });
  pg.on('error', (err) => console.error('[api-stub] pg', err.message));
  const guard = createAdmissionGuard({
    redis, pg, apiTaskCount: Number(env.API_TASK_COUNT ?? 1),
    jwksUrl: env.WR_JWKS_URL ?? `http://localhost:${env.QUEUE_HTTP_PORT ?? 3000}/wr/v1/.well-known/jwks.json`,
    logger: console,
  });
  const app = await buildApiStub({
    guard,
    identityJwksUrl: env.MOCK_IDENTITY_JWKS ?? env.IDENTITY_JWKS_URL ?? 'http://localhost:4010/.well-known/jwks.json',
    logger: env.LOG_LEVEL ? { level: env.LOG_LEVEL } : true,
  });
  await app.listen({ port: Number(env.API_STUB_PORT ?? 4020), host: env.HOST ?? '127.0.0.1' });
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  run().catch((e) => { console.error(e); process.exit(1); });
}
