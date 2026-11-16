import type { Redis } from 'ioredis';
import type { Pool } from 'pg';
import { WrError, type WrErrorCode } from '@dticket/wr-core';
import { RevocationChecker, RevocationUnknownError } from './revocation.js';
import { StateResolver } from './state.js';
import { HoldValve } from './valve.js';
import { AdmissionVerifier, extractToken, parseCookies } from './verify.js';
import { RedisBreaker, silentLogger, type Clock, type GuardLogger } from './util.js';

export interface GuardTuning {
  /** cfg state cache (§7.9 step 1), default 1000 ms. */
  stateCacheMs: number;
  /** PG live-session cache (state + epoch fallback), default 5000 ms. */
  pgStateCacheMs: number;
  /** rv:{jti} / rvc:{sub} per-value cache, default 1000 ms. */
  revocationCacheMs: number;
  /** PG revocation list refresh while Redis is down, default 30 000 ms. */
  pgRevocationRefreshMs: number;
  /**
   * Redis call timeout, default 250 ms. A timeout on a connected client is "slow" (503); only a lost
   * connection, or 5 failures within 2 s (breaker, open 5 s), count as "Redis down" (in-process fallbacks).
   */
  redisTimeoutMs: number;
  /** JWKS cache, default 10 min (§5.2). */
  jwksCacheMaxAgeMs: number;
  /** JWKS fetch timeout, default 500 ms (a failure falls back to the last good JWKS). */
  jwksTimeoutMs: number;
  /** Spacing between two holds of one admission, default 3000 ms. */
  holdSpacingMs: number;
  /** Bound on the in-process per-jti budget, default 100 000. */
  localBudgetMaxEntries: number;
}

const DEFAULT_TUNING: GuardTuning = {
  stateCacheMs: 1_000, pgStateCacheMs: 5_000, revocationCacheMs: 1_000, pgRevocationRefreshMs: 30_000,
  redisTimeoutMs: 250, jwksCacheMaxAgeMs: 600_000, jwksTimeoutMs: 500, holdSpacingMs: 3_000, localBudgetMaxEntries: 100_000,
};

export interface GuardDeps {
  redis: Redis;
  pg: Pool;
  /** queue's `GET /wr/v1/.well-known/jwks.json`. */
  jwksUrl: string;
  qid?: 'main';
  /** Number of api tasks sharing holdRate when Redis is down (§7.9 step 6). */
  apiTaskCount: number;
  clock?: Clock;
  logger?: GuardLogger;
  tuning?: Partial<GuardTuning>;
}

export interface GuardRequest {
  headers: Record<string, string | string[] | undefined>;
  cookies?: Record<string, string | undefined>;
  /** The authenticated buyer (identity token `sub`). */
  customerId: string;
  /** Original path + query, for ADMISSION_REQUIRED's queueUrl. Default `/v1/me/orders`. */
  url?: string;
}

export type AdmissionGuard = ((req: GuardRequest) => Promise<void>) & {
  readonly stateResolver: StateResolver;
  readonly valve: HoldValve;
  readonly revocations: RevocationChecker;
};

/**
 * §7.9 AdmissionGuard for `POST /v1/me/orders` only. Order: state → token → verify → revocation →
 * valve 2 per admission → valve 2 global (the last two are one atomic Lua; a global 503 burns no budget).
 * Throws WrError; resolves when the request may create a hold.
 */
export function createAdmissionGuard(deps: GuardDeps): AdmissionGuard {
  const t = { ...DEFAULT_TUNING, ...deps.tuning };
  const qid = deps.qid ?? 'main';
  const clock = deps.clock ?? Date.now;
  const log = deps.logger ?? silentLogger;
  const stateResolver = new StateResolver({
    redis: deps.redis, pg: deps.pg, qid, clock, cacheMs: t.stateCacheMs, pgCacheMs: t.pgStateCacheMs,
    redisTimeoutMs: t.redisTimeoutMs, logger: log,
  });
  const verifier = new AdmissionVerifier({
    jwksUrl: deps.jwksUrl, clock, jwksCacheMaxAgeMs: t.jwksCacheMaxAgeMs, jwksTimeoutMs: t.jwksTimeoutMs, logger: log,
  });
  // M2: one breaker for the guard's Redis calls: a burst of failures anywhere means Redis is down
  const breaker = new RedisBreaker({ clock });
  const revocations = new RevocationChecker({
    redis: deps.redis, pg: deps.pg, qid, clock, cacheMs: t.revocationCacheMs, pgRefreshMs: t.pgRevocationRefreshMs,
    redisTimeoutMs: t.redisTimeoutMs, breaker, logger: log,
  });
  const valve = new HoldValve({
    redis: deps.redis, qid, clock, apiTaskCount: deps.apiTaskCount, spacingMs: t.holdSpacingMs,
    redisTimeoutMs: t.redisTimeoutMs, localMaxEntries: t.localBudgetMaxEntries, breaker, logger: log,
  });

  const guard = async (req: GuardRequest): Promise<void> => {
    // 1. state
    const snap = await stateResolver.snapshot();
    if (snap.state === 'OFF') return;
    // 2. token
    const token = extractToken(req.headers, req.cookies ?? parseCookies(req.headers.cookie));
    if (!token) {
      throw new WrError('ADMISSION_REQUIRED', { queueUrl: `/waiting?return=${encodeURIComponent(req.url ?? '/v1/me/orders')}` });
    }
    // 3. verify
    const a = await verifier.verify(token);
    if (snap.epoch === null) {
      // neither Redis nor PG can name the session: cannot check ep → fail closed, transiently
      log.error('admission guard: no epoch known, refusing holds');
      throw new WrError('INVENTORY_BUSY', { retryAfterS: 1 });
    }
    if (a.ep !== snap.epoch) throw new WrError('ADMISSION_INVALID');
    if (a.sub.toLowerCase() !== req.customerId.toLowerCase()) throw new WrError('ADMISSION_INVALID');
    // 4. revocation
    let revoked: boolean;
    try {
      // rv:/rvc: are only trusted when the state was read from a Redis that has not lost its data and is
      // not RECOVERING (recovery restores revocations last, §9.1); otherwise the PG list is checked too
      const pgAuthoritative = snap.source !== 'redis' || snap.state === 'RECOVERING' || snap.bootMissing;
      revoked = await revocations.isRevoked(a.jti, a.sub, snap.sessionId, { pgAuthoritative });
    } catch (err) {
      if (err instanceof RevocationUnknownError) throw new WrError('INVENTORY_BUSY', { retryAfterS: 1 });
      throw err;
    }
    if (revoked) throw new WrError('ADMISSION_INVALID');
    // 5–6. valve 2
    await valve.check(a.sub, a.jti, {
      limits: { holdBudget: snap.holdBudget, holdRate: snap.holdRate },
      recovering: snap.state === 'RECOVERING' || snap.bootMissing,
    });
  };
  return Object.assign(guard, { stateResolver, valve, revocations });
}

// ---------- Fastify ----------

const MESSAGES: Partial<Record<WrErrorCode, string>> = {
  ADMISSION_REQUIRED: 'An admission from the waiting room is required.',
  ADMISSION_INVALID: 'The admission is not valid.',
  ADMISSION_EXPIRED: 'The admission has expired.',
  HOLD_BUDGET_EXCEEDED: 'Too many order attempts for this admission.',
  INVENTORY_BUSY: 'Checkout is busy; retry shortly.',
};

/** `{error:{code,message,details}}` with HTTP_STATUS, as every dticket API answers (§7.8). */
export function renderWrError(err: WrError): { status: number; headers: Record<string, string>; body: object } {
  const headers: Record<string, string> = {};
  const d = err.details as { retryAfterS?: number; retryAfterMs?: number | null } | undefined;
  if (err.code === 'INVENTORY_BUSY') headers['retry-after'] = String(d?.retryAfterS ?? 1);
  else if (typeof d?.retryAfterMs === 'number' && d.retryAfterMs > 0) headers['retry-after'] = String(Math.ceil(d.retryAfterMs / 1000));
  return {
    status: err.httpStatus, headers,
    body: { error: { code: err.code, message: MESSAGES[err.code] ?? err.code, details: err.details ?? {} } },
  };
}

interface HookRequest { headers: Record<string, string | string[] | undefined>; url: string }
interface HookReply { code(status: number): HookReply; headers(h: Record<string, string>): HookReply; send(body: unknown): unknown }

/**
 * Fastify `preHandler` for `POST /v1/me/orders`. `getCustomerId` returns the authenticated buyer (run the
 * auth hook first). A WrError is answered here; anything else propagates to Fastify's error handler.
 */
export function admissionPreHandler<Req extends HookRequest>(
  guard: (req: GuardRequest) => Promise<void>,
  getCustomerId: (req: Req) => string | Promise<string>,
) {
  return async (request: Req, reply: HookReply): Promise<unknown> => {
    const customerId = await getCustomerId(request);
    try {
      await guard({ headers: request.headers, cookies: parseCookies(request.headers.cookie), customerId, url: request.url });
    } catch (err) {
      if (!(err instanceof WrError)) throw err;
      const r = renderWrError(err);
      return reply.code(r.status).headers(r.headers).send(r.body);
    }
    return undefined;
  };
}
